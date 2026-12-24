package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/store"
)

// The status dashboard samples counters on a fixed cadence; the ring holds
// three hours of history (the largest selectable window). Charts never draw
// more than ~drawnPoints points — longer windows are bucketed server-side, so
// render cost is constant regardless of window or uptime.
const (
	statusEvery = 5 * time.Second
	ringCap     = 3 * 60 * 12 // 3h of 5s samples
	drawnPoints = 120
)

// statusPoint is one sampled interval.
type statusPoint struct {
	ReqPerSec float64
	LatMs     float64 // mean request latency over the interval
	NarBps    float64 // NAR payload bytes/s served
	Stored    int64   // on-disk bytes at sample time
}

type statusRing struct {
	mu  sync.Mutex
	pts []statusPoint
	// lastReq is pull+push (the rate chart shows all cache traffic);
	// lastPull/lastDurNs feed the latency chart, which is pull-only.
	lastReq, lastPull, lastDurNs, lastNar int64
	global                                store.Global // cached; refreshed every globalEveryTicks
	tick                                  int
	// current-minute accumulator, flushed to the store on minute rollover
	curMin                 int64
	minReq, minLat, minBps float64
}

// globalEveryTicks spaces out GlobalStats refreshes: the stored-bytes sum is a
// chunks-table scan, and 60s freshness is plenty for a dashboard KPI. All other
// chart data comes from in-process atomics and costs nothing.
const globalEveryTicks = 12

// startStatusSampler samples until ctx ends, then saves what the last tick has
// not. Cancel ctx once the requests to be counted are done.
func (s *Server) startStatusSampler(ctx context.Context) {
	s.background.Go(func() {
		s.sampleStatus() // prime the ring and the cached GlobalStats right away
		t := time.NewTicker(statusEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				s.recordStatus()
				s.stat.mu.Lock()
				m := s.stat.minuteLocked()
				s.stat.mu.Unlock()
				s.saveMinute(m)
				return
			case <-t.C:
				s.recordStatus()
			}
		}
	})
}

func (s *Server) recordStatus() {
	s.sampleStatus()
	s.flushEgress()
	s.persistCounters()
}

// minuteLocked is the rollup of the minute being accumulated, as it stands.
func (r *statusRing) minuteLocked() store.MetricMinute {
	return store.MetricMinute{TS: r.curMin, Req: r.minReq, Lat: r.minLat, Bps: r.minBps, Stored: r.global.StoredBytes}
}

func (s *Server) saveMinute(m store.MetricMinute) {
	if err := s.db.AddMetricMinute(m); err != nil {
		log.Printf("status: persist metrics minute: %v", err)
	}
}

func (s *Server) sampleStatus() {
	m := &s.metrics
	pull, dur, nar := m.reqTotal.Load(), m.reqDurNs.Load(), m.narBytes.Load()
	req := pull + m.pushReq.Load()

	r := &s.stat
	r.mu.Lock()
	needGlobal := r.tick%globalEveryTicks == 0
	r.tick++
	r.mu.Unlock()
	var g store.Global
	if needGlobal {
		var err error
		g, err = s.db.GlobalStats() // queried outside the lock so reads never stall on it
		if err != nil {
			log.Printf("status: refresh global stats: %v", err)
			needGlobal = false
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if needGlobal {
		r.global = g
	} else {
		g = r.global
	}
	dreq := req - r.lastReq
	secs := statusEvery.Seconds()
	p := statusPoint{ReqPerSec: float64(dreq) / secs, NarBps: float64(nar-r.lastNar) / secs, Stored: g.StoredBytes}
	// Latency is pull-only: a chunk upload legitimately takes seconds and
	// would drown the sub-ms serving latency this chart is for.
	if dpull := pull - r.lastPull; dpull > 0 {
		p.LatMs = float64(dur-r.lastDurNs) / float64(dpull) / 1e6
	}
	r.lastReq, r.lastPull, r.lastDurNs, r.lastNar = req, pull, dur, nar
	r.pts = append(r.pts, p)
	if len(r.pts) > ringCap {
		r.pts = r.pts[len(r.pts)-ringCap:]
	}

	// Roll the current minute; flush the finished one outside the lock (the
	// DB writer must never be waited on while readers want this mutex).
	minute := time.Now().Unix() / 60 * 60
	if r.curMin != 0 && minute != r.curMin {
		finished := r.minuteLocked()
		s.background.Go(func() { s.saveMinute(finished) })
		r.minReq, r.minLat, r.minBps = 0, 0, 0
	}
	r.curMin = minute
	r.minReq = max(r.minReq, p.ReqPerSec)
	r.minLat = max(r.minLat, p.LatMs)
	r.minBps = max(r.minBps, p.NarBps)
}

// seriesSet is one computed dashboard window: four aligned series plus their
// slot timestamps and the window bounds (unix seconds).
type seriesSet struct {
	req, lat, bps, stored []float64
	times                 []int64
	minT, maxT            int64
	fromStr, toStr        string // set on custom ranges
}

// statusSeries computes the chart series for a range. Live windows ≤3h come
// from the in-memory 5s ring; longer presets and custom date ranges read the
// persisted minute rollups. At most drawnPoints points per chart, always.
func (s *Server) statusSeries(q statusRangeQ) seriesSet {
	s.stat.mu.Lock()
	g := s.stat.global
	liveReq, liveLat, liveBps := s.stat.minReq, s.stat.minLat, s.stat.minBps
	s.stat.mu.Unlock()

	// Rollup-backed ranges that reach "now" lag up to a minute behind; patch
	// the newest slot with the in-progress minute so live views read live.
	patchLive := func(set *seriesSet) {
		vals := []float64{liveReq, liveLat, liveBps, float64(g.StoredBytes)}
		for i, sl := range [][]float64{set.req, set.lat, set.bps, set.stored} {
			if len(sl) > 0 {
				sl[len(sl)-1] = max(sl[len(sl)-1], vals[i])
			}
		}
	}

	var set seriesSet
	now := time.Now().Unix()
	switch {
	case q.Custom:
		set.fromStr = q.From.Format(time.DateOnly)
		set.toStr = q.To.AddDate(0, 0, -1).Format(time.DateOnly)
		set.minT, set.maxT = q.From.Unix(), q.To.Unix()
		if set.maxT > now {
			set.maxT = now // don't chart the not-yet part of today
		}
		set.req, set.lat, set.bps, set.stored, set.times = s.rangeSeries(set.minT, q.To.Unix())
		if !q.To.Before(time.Now()) {
			patchLive(&set)
		}
	case q.WinMin > 180: // beyond the ring: minute rollups
		set.minT, set.maxT = now-int64(q.WinMin)*60, now
		set.req, set.lat, set.bps, set.stored, set.times = s.rangeSeries(set.minT, set.maxT)
		patchLive(&set)
	default: // live 5s ring
		set.minT, set.maxT = now-int64(q.WinMin)*60, now
		winSamples := q.WinMin * 60 / int(statusEvery.Seconds())
		s.stat.mu.Lock()
		pts := s.stat.pts
		if len(pts) > winSamples {
			pts = pts[len(pts)-winSamples:]
		}
		pts = append([]statusPoint(nil), pts...)
		s.stat.mu.Unlock()
		for _, p := range pts {
			set.req = append(set.req, p.ReqPerSec)
			set.lat = append(set.lat, p.LatMs)
			set.bps = append(set.bps, p.NarBps)
			set.stored = append(set.stored, float64(p.Stored))
		}
		per := (winSamples + drawnPoints - 1) / drawnPoints // samples per drawn point
		set.req, set.lat, set.bps, set.stored = bucketMax(set.req, per), bucketMax(set.lat, per), bucketMax(set.bps, per), bucketMax(set.stored, per)
		// Pad the not-yet-sampled head of the window with zeros, same as the
		// rollup views: the zero line spans the whole window instead of the
		// chart starting mid-air at process start.
		fullSlots := (winSamples + per - 1) / per
		if pad := fullSlots - len(set.req); pad > 0 {
			zero := make([]float64, pad)
			set.req = append(append([]float64{}, zero...), set.req...)
			set.lat = append(append([]float64{}, zero...), set.lat...)
			set.bps = append(append([]float64{}, zero...), set.bps...)
			set.stored = append(append([]float64{}, zero...), set.stored...)
		}
		stepSec := int64(per) * int64(statusEvery.Seconds())
		set.times = make([]int64, len(set.req))
		for i := range set.times {
			set.times[i] = set.maxT - int64(len(set.times)-1-i)*stepSec
		}
	}
	return set
}

var (
	fmtReq = func(v float64) string { return fmt.Sprintf("%.1f/s", v) }
	fmtLat = func(v float64) string { return fmt.Sprintf("%.1f ms", v) }
	fmtBps = func(v float64) string { return humanBytes(int64(v)) + "/s" }
	fmtB   = func(v float64) string { return humanBytes(int64(v)) }
)

// statusData builds the page view model (initial server render; the poller
// keeps it fresh through the JSON endpoint afterwards).
func (s *Server) statusData(ctx context.Context, q statusRangeQ) views.StatusData {
	_, healthErr := s.db.ListCaches()
	m := &s.metrics
	set := s.statusSeries(q)

	s.stat.mu.Lock()
	g := s.stat.global
	s.stat.mu.Unlock()

	d := views.StatusData{
		Healthy:   healthErr == nil,
		Uptime:    humanDur(time.Since(s.started)),
		HitPct:    hitPct(m.narinfoHit.Load(), m.narinfoMiss.Load()),
		Global:    g,
		AuthFails: m.authFailures.Load(),
		NarServed: m.narServed.Load(),
		Requests:  m.reqTotal.Load() + m.pushReq.Load(),

		PathsPushed:  m.pathsPushed.Load(),
		PathsAdopted: m.pathsAdopted.Load(),
		ChunksRecv:   m.chunksRecv.Load(),
		ChunksDedup:  m.chunksDedup.Load(),

		Bytes:   humanBytes,
		Updated: time.Now().Format("15:04:05"),
		Window:  q.WinMin,
		From:    set.fromStr,
		To:      set.toStr,
	}
	d.Charts = []views.ChartData{
		statusChartData(chartRequests, views.T(ctx, "status.req"), set.req, set.times, fmtReq),
		statusChartData(chartLatency, views.T(ctx, "status.lat"), set.lat, set.times, fmtLat),
		statusChartData(chartThroughput, views.T(ctx, "status.thru"), set.bps, set.times, fmtBps),
		statusChartData(chartStored, views.T(ctx, "status.storedchart"), set.stored, set.times, fmtB),
	}
	return d
}

const (
	chartRequests   = "req"
	chartLatency    = "lat"
	chartThroughput = "thru"
	chartStored     = "stored"
)

// statusChartMeta pins each chart's drawn-point scale and line color. Scaling
// byte series to MiB keeps the Y axis readable; colors must be literal (the
// canvas can't resolve var()/color-mix).
//
// Four fixed categorical slots, in this order, one set for both themes: these
// steps are chosen against the dark surface and still clear every hard gate on
// the light one (worst adjacent CVD dE 8.4, normal vision 19.8). The pair they
// replace sat 14 degrees of hue apart, which drew throughput and stored as the
// same amber. Yellow lands a hair under 3:1 on white, which the relief rule
// allows because every chart carries its title and current value as text.
var statusChartMeta = map[string]struct {
	Scale float64
	Color string
}{
	chartRequests:   {1, "#3987e5"},       // categorical slot 1, blue
	chartLatency:    {1, "#d95926"},       // slot 2, orange
	chartThroughput: {1 << 20, "#199e70"}, // slot 3, aqua
	chartStored:     {1 << 20, "#c98500"}, // slot 4, yellow
}

// statusChartJSON is one chart's slice of the polled JSON payload.
type statusChartJSON struct {
	Cur    string       `json:"cur"`
	Peak   string       `json:"peak"`
	Points [][2]float64 `json:"points"` // [unix ms, value]
}

// statusJSON is the poll payload: formatted KPI strings plus raw chart
// points. The client only places these values; every number is computed here.
type statusJSON struct {
	Healthy   bool   `json:"healthy"`
	Uptime    string `json:"uptime"`
	HitPct    string `json:"hitPct"`
	Stored    string `json:"stored"`
	Paths     string `json:"paths"`
	Nars      string `json:"nars"`
	Requests  string `json:"requests"`
	AuthFails string `json:"authFails"`
	// Push side, mirroring the tiles the poller refreshes.
	PathsPushed  string                     `json:"pathsPushed"`
	PathsAdopted string                     `json:"pathsAdopted"`
	ChunksRecv   string                     `json:"chunksRecv"`
	ChunksDedup  string                     `json:"chunksDedup"`
	Updated      string                     `json:"updated"`
	MinT         int64                      `json:"minT"` // unix ms, chart x range
	MaxT         int64                      `json:"maxT"`
	Charts       map[string]statusChartJSON `json:"charts"`
}

func (s *Server) buildStatusJSON(q statusRangeQ) statusJSON {
	_, healthErr := s.db.ListCaches()
	m := &s.metrics
	set := s.statusSeries(q)

	s.stat.mu.Lock()
	g := s.stat.global
	s.stat.mu.Unlock()

	chart := func(id string, vals []float64, f func(float64) string) statusChartJSON {
		scale := statusChartMeta[id].Scale
		c := statusChartJSON{Points: make([][2]float64, len(vals))}
		for i, v := range vals {
			c.Points[i] = [2]float64{float64(set.times[i] * 1000), v / scale}
		}
		if len(vals) > 0 {
			c.Cur = f(vals[len(vals)-1])
			if m := maxOf(vals); m > 0 {
				c.Peak = f(m)
			}
		}
		return c
	}
	return statusJSON{
		Healthy:   healthErr == nil,
		Uptime:    humanDur(time.Since(s.started)),
		HitPct:    hitPct(m.narinfoHit.Load(), m.narinfoMiss.Load()),
		Stored:    humanBytes(g.StoredBytes),
		Paths:     views.Count(g.Paths),
		Nars:      views.Count(m.narServed.Load()),
		Requests:  views.Count(m.reqTotal.Load() + m.pushReq.Load()),
		AuthFails: views.Count(m.authFailures.Load()),

		PathsPushed:  views.Count(m.pathsPushed.Load()),
		PathsAdopted: views.Count(m.pathsAdopted.Load()),
		ChunksRecv:   views.Count(m.chunksRecv.Load()),
		ChunksDedup:  views.Count(m.chunksDedup.Load()),

		Updated: time.Now().Format("15:04:05"),
		MinT:    set.minT * 1000,
		MaxT:    set.maxT * 1000,
		Charts: map[string]statusChartJSON{
			chartRequests:   chart(chartRequests, set.req, fmtReq),
			chartLatency:    chart(chartLatency, set.lat, fmtLat),
			chartThroughput: chart(chartThroughput, set.bps, fmtBps),
			chartStored:     chart(chartStored, set.stored, fmtB),
		},
	}
}

// rangeSeries buckets persisted minute rollups for [from, to) into exactly
// drawnPoints slots per metric (max per slot; empty slots stay zero, so
// downtime gaps are visible instead of interpolated away). times holds each
// slot's start timestamp.
func (s *Server) rangeSeries(from, to int64) (reqRate, latMs, narBps, stored []float64, times []int64) {
	rows, err := s.db.MetricRange(from, to)
	if err != nil || to <= from {
		return nil, nil, nil, nil, nil
	}
	reqRate = make([]float64, drawnPoints)
	latMs = make([]float64, drawnPoints)
	narBps = make([]float64, drawnPoints)
	stored = make([]float64, drawnPoints)
	times = make([]int64, drawnPoints)
	span := to - from
	for i := range times {
		times[i] = from + int64(i)*span/int64(drawnPoints)
	}
	for _, r := range rows {
		i := int((r.TS - from) * int64(drawnPoints) / span)
		if i < 0 || i >= drawnPoints {
			continue
		}
		reqRate[i] = max(reqRate[i], r.Req)
		latMs[i] = max(latMs[i], r.Lat)
		narBps[i] = max(narBps[i], r.Bps)
		stored[i] = max(stored[i], float64(r.Stored))
	}
	return reqRate, latMs, narBps, stored, times
}

// bucketMax groups per consecutive samples into their max, aligned from the
// newest edge so the freshest drawn point is a full bucket. Max (not mean)
// keeps spikes visible and the peak label honest with the drawn curve.
func bucketMax(vals []float64, per int) []float64 {
	if per <= 1 {
		return vals
	}
	out := make([]float64, 0, (len(vals)+per-1)/per)
	for hi := len(vals); hi > 0; hi -= per {
		lo := max(hi-per, 0)
		m := 0.0
		for _, v := range vals[lo:hi] {
			if v > m {
				m = v
			}
		}
		out = append(out, m)
	}
	slices.Reverse(out)
	return out
}

// statusRangeQ is a validated chart range: either a live preset window
// (WinMin minutes back from now) or a custom date range [From, To).
type statusRangeQ struct {
	WinMin   int
	From, To time.Time
	Custom   bool
}

// statusPresets are the allowed live windows in minutes. Windows past the
// ring (>180) read minute rollups from the store instead.
var statusPresets = map[string]int{
	"10": 10, "30": 30, "60": 60, "180": 180,
	"720": 720, "1440": 1440, "10080": 10080, "43200": 43200,
}

// statusRange validates the window/from/to query params. A parseable from+to
// pair wins over the preset; anything invalid falls back to the default.
func statusRange(r *http.Request) statusRangeQ {
	if from, err := time.ParseInLocation(time.DateOnly, r.URL.Query().Get(views.FieldFrom), time.Local); err == nil {
		if to, err := time.ParseInLocation(time.DateOnly, r.URL.Query().Get(views.FieldTo), time.Local); err == nil && !to.Before(from) {
			return statusRangeQ{From: from, To: to.AddDate(0, 0, 1), Custom: true} // To is inclusive
		}
	}
	if m, ok := statusPresets[r.URL.Query().Get(views.FieldWindow)]; ok {
		return statusRangeQ{WinMin: m}
	}
	return statusRangeQ{WinMin: 60}
}

// statusChartData packages one series (header strings + drawn points) for the
// server-side templui chart render. Cur/Peak format the raw values; drawn
// points are scaled per statusChartMeta.
func statusChartData(id, label string, vals []float64, times []int64, f func(float64) string) views.ChartData {
	meta := statusChartMeta[id]
	c := views.ChartData{ID: id, Label: label, Color: meta.Color}
	c.Points = make([]float64, len(vals))
	c.Labels = make([]string, len(vals))
	// Windows longer than two days need the date on the axis — bare HH:MM
	// repeats meaninglessly across a 7d/30d span.
	layout := "15:04"
	if len(times) > 1 && times[len(times)-1]-times[0] > 48*3600 {
		layout = "2/1 15:04"
	}
	for i, v := range vals {
		c.Points[i] = v / meta.Scale
		if i < len(times) {
			c.Labels[i] = time.Unix(times[i], 0).Format(layout)
		}
	}
	if len(vals) == 0 {
		return c
	}
	c.Cur = f(vals[len(vals)-1])
	if m := maxOf(vals); m > 0 {
		c.Peak = f(m)
	}
	return c
}

func maxOf(vals []float64) float64 {
	m := 0.0
	for _, v := range vals {
		if v > m {
			m = v
		}
	}
	return m
}

// statusRate whitelists the dashboard poll interval (seconds).
func statusRate(r *http.Request) int {
	switch r.URL.Query().Get(views.FieldRate) {
	case "2":
		return 2
	case "10":
		return 10
	case "30":
		return 30
	case "60":
		return 60
	default:
		return 5
	}
}

// hitPct formats the narinfo hit ratio, "—" before any traffic. One decimal
// where it matters: truncating 99.9% to 99% misreads a healthy cache.
func hitPct(hits, misses int64) string {
	if hits+misses == 0 {
		return "—"
	}
	p := 100 * float64(hits) / float64(hits+misses)
	return strings.TrimSuffix(fmt.Sprintf("%.1f", p), ".0") + "%"
}

// humanDur renders an uptime coarsely: 45s, 12m, 3h 20m, 5d 4h.
func humanDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	d := s.statusData(r.Context(), statusRange(r))
	d.Rate = statusRate(r)
	d.Nav = s.nav(r, s.currentUser(r))
	views.StatusPage(d).Render(r.Context(), w)
}

// handleStatusData is the polling target: pure JSON, applied client-side to
// the existing chart instances (no DOM swaps, no blink). Same admin gate as
// the page it feeds, but a plain 403 — a JSON poller must not be redirected
// to the login page.
func (s *Server) handleStatusData(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if u == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !u.Superadmin() {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	jsonOut(w, s.buildStatusJSON(statusRange(r)))
}

// wantsJSON reports whether a health/metrics request asked for the JSON shape.
func wantsJSON(r *http.Request) bool {
	return r.URL.Query().Get(views.FieldFormat) == "json" ||
		strings.Contains(r.Header.Get(api.HeaderAccept), "application/json")
}
