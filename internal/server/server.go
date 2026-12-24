// Package server wires the HTTP surface: the standard Nix binary-cache protocol
// (pull) and xilo's own push API. One cache lives under /{ns}/{cache}/….
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/klauspost/compress/zstd"
	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/server/views"
	"github.com/stubbedev/xilo/internal/storage"
	"github.com/stubbedev/xilo/internal/store"
)

type Server struct {
	cfg           *config.Config
	db            *store.DB
	sts           map[string]storage.Storage // named blob backends
	enc           *zstd.Encoder              // EncodeAll — safe for concurrent use
	dec           *zstd.Decoder              // DecodeAll — safe for concurrent use
	sess          *sessions
	passkeyRegs   ceremonies
	passkeyLogins ceremonies
	// webAuthn builds the relying party on first use (memoized).
	webAuthn    func() (*webauthn.WebAuthn, error)
	uploadSem   chan struct{} // bounds concurrent server-side chunk encode+store
	verifySem   chan struct{} // bounds concurrent reassembly checks
	gzipSem     chan struct{} // bounds concurrent gzip streams
	allowances  *uploadAllowances
	sharedAhead chan struct{}   // prefetch slots remote streams borrow (see window)
	logins      *attemptLimiter // throttles bcrypt attempts per IP
	stepUps     *attemptLimiter
	niCache     *narinfoCache // rendered+signed narinfo bodies
	cacheRows   *versioned[cacheRef, *store.Cache]
	tokenRows   *versioned[string, *store.Token] // by hash of the secret
	narinfos    *versioned[pathRef, narinfoEnt]
	absent      *versioned[pathRef, struct{}]
	narPlans    *versioned[pathRef, *narPlan]
	vfCache     *verifyCache // chunk lists already proven to reassemble
	touches     *touchLog
	// chunkFilters memoizes the per-storage chunk presence filter served to
	// pushers (storage name → *chunkFilterBody).
	chunkFilters sync.Map
	egress       sync.Map // accountID (int64) → *atomic.Int64 pending NAR bytes
	metrics      metrics
	stat         statusRing
	started      time.Time
	// lastSavedCounters is the JSON of the last persisted metrics snapshot;
	// after New, only the status-sampler goroutine touches it.
	lastSavedCounters string
	// background tracks the loops RunContext starts so it can wait them out
	// before returning: the caller closes the DB right after, and what a loop
	// writes later is lost.
	background sync.WaitGroup
	// sweeping is held by the running sweep, sweepAsked by the next one.
	sweeping   chan struct{}
	sweepAsked chan struct{}
	sweepDelay time.Duration
	// gcPolicy is the gc block, parsed once in New.
	gcPolicy config.GCPolicy
	// fsckPolicy is the fsck block, parsed once in New.
	fsckPolicy config.FsckPolicy
}

func New(cfg *config.Config, db *store.DB, sts map[string]storage.Storage) (*Server, error) {
	gcPolicy, err := cfg.GC.Policy()
	if err != nil {
		return nil, err
	}
	fsckPolicy, err := cfg.Fsck.Policy()
	if err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstdLevel(cfg.Compression.Level)))
	if err != nil {
		return nil, err
	}
	// Cap decoder memory: chunk bodies decode to at most one max-sized chunk,
	// so a hostile (push-authed) client can't send a zstd bomb that blows the
	// heap. Floor at the klauspost minimum window.
	decMax := uint64(cfg.Chunking.MaxSize)
	if t := uint64(cfg.Chunking.NarThreshold); t > decMax {
		decMax = t
	}
	decMax += 1 << 20 // match maxChunkBody slack
	if decMax < 1<<20 {
		decMax = 1 << 20
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(decMax))
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, db: db, sts: sts, enc: enc, dec: dec,
		sess:        newSessions(db),
		started:     time.Now(),
		touches:     newTouchLog(db),
		uploadSem:   make(chan struct{}, max(4, 2*runtime.NumCPU())),
		verifySem:   make(chan struct{}, max(2, runtime.NumCPU())),
		gzipSem:     make(chan struct{}, max(2, runtime.NumCPU())),
		allowances:  newUploadAllowances(max(gcPolicy.Grace, time.Hour)+gcPolicy.Interval, db.StorageUsage),
		sweeping:    make(chan struct{}, 1),
		sweepAsked:  make(chan struct{}, 1),
		sweepDelay:  sweepDelay,
		sharedAhead: make(chan struct{}, sharedAhead),
		logins:      newAttemptLimiter(),
		stepUps:     newAttemptLimiter(),
		niCache:     newNarinfoCache(narinfoCacheBytes),
		cacheRows:   newVersioned[cacheRef, *store.Cache](1024),
		tokenRows:   newVersioned[string, *store.Token](1024),
		narinfos:    newVersioned[pathRef, narinfoEnt](narinfoCacheBytes),
		absent:      newVersioned[pathRef, struct{}](32768),
		narPlans:    newVersioned[pathRef, *narPlan](32768),
		vfCache:     newVerifyCache(8192), // 32B keys ⇒ well under 1MB
		webAuthn:    newWebAuthn(cfg),
		gcPolicy:    gcPolicy,
		fsckPolicy:  fsckPolicy,
	}
	s.restoreCounters()
	return s, nil
}

// zstdLevel maps a config level name to a klauspost encoder level.
func zstdLevel(name string) zstd.EncoderLevel {
	switch name {
	case "fastest":
		return zstd.SpeedFastest
	case "better":
		return zstd.SpeedBetterCompression
	case "best":
		return zstd.SpeedBestCompression
	default:
		return zstd.SpeedDefault
	}
}

// router is the half of http.ServeMux that registers routes, so a test can
// enumerate every one of them.
type router interface {
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.registerRoutes(mux)
	s.registerStatic(mux)
	return guardForms(mux)
}

func (s *Server) registerRoutes(mux router) {
	// The binary-cache protocol lives on its own mux: its /{ns}/{cache}/…
	// wildcards would otherwise conflict with /admin/cache/{ns}/{name}. The
	// root mux's literal prefixes (admin, api, static, …) win; everything
	// else falls through to the cache mux.
	// Caches mount under /c/{account}/{cache}/… so account slugs never fight
	// top-level routes for names.
	mux.HandleFunc(onGet+api.RouteCacheInfo, s.handleCacheInfo)
	mux.HandleFunc(onGet+api.RouteNar, s.handleNar)
	mux.HandleFunc(onGet+api.RouteNarinfo, s.handleNarinfo) // *.narinfo

	// Push API.
	mux.HandleFunc(onGet+api.RoutePushConfig, s.handleConfig)
	mux.HandleFunc(onPost+api.RouteMissingPaths, s.handleMissingPaths)
	mux.HandleFunc(onPost+api.RouteMissingChunks, s.handleMissingChunks)
	mux.HandleFunc(onGet+api.RouteChunkFilter, s.handleChunkFilter)
	mux.HandleFunc(onPut+api.RouteChunk, s.handlePutChunk)
	mux.HandleFunc(onPut+api.RoutePath, s.handlePutPath)

	s.registerAdmin(mux)
	s.registerAdminAPI(mux)
	if s.cfg.SelfService {
		s.registerTenancy(mux)
	}
	s.registerPasskeyRoutes(mux)
	if os.Getenv("XILO_DEV") != "" {
		// `just dev`: the page holds this stream open; when air restarts the
		// binary the stream drops, and the reconnect is the reload signal.
		views.DevMode = true
		mux.HandleFunc("GET /dev/events", devEvents)
	}
	mux.HandleFunc(onGet+api.RouteHealth, s.handleHealth)
	mux.HandleFunc(onGet+api.RouteMetrics, s.handleMetrics)
	mux.HandleFunc("GET /", s.handleIndex)
}

// Close waits out the server's background work and writes what it still
// holds. Call it once RunContext has returned and no handler runs any more,
// and before the store is closed.
func (s *Server) Close() {
	s.background.Wait()
	s.touches.close()
}

func (s *Server) Run() error {
	return s.RunContext(context.Background())
}

// RunContext serves until the context is cancelled or SIGINT/SIGTERM, then
// shuts down gracefully (drains in-flight requests).
func (s *Server) RunContext(ctx context.Context) error {
	// Background loops get the signal-aware ctx so they stop at shutdown
	// instead of writing to a closed DB.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Cancel the loops on every return path, not just the signalled one, and
	// let a sweep already running finish before the caller closes the DB.
	ctx, stopBG := context.WithCancel(ctx)
	// The sampler outlives the drain, so its final save counts those requests.
	samplerCtx, stopSampler := context.WithCancel(context.WithoutCancel(ctx))
	defer func() { stopBG(); stopSampler(); s.background.Wait() }()
	defer reqLog.flush()
	s.startGC(ctx)
	s.startFsck(ctx)
	s.startAuditPrune(ctx)
	s.startStatusSampler(samplerCtx)

	srv := s.httpServer()

	errc := make(chan error, 1)
	go func() {
		log.Printf("xilo listening on %s (storage=%s)", s.cfg.Listen, s.cfg.Storage.Backend)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		log.Printf("shutting down…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// cloudflareProxyIdle is how long Cloudflare keeps an idle origin connection
// open for reuse, the longest reuse window of the common reverse proxies.
const cloudflareProxyIdle = 900 * time.Second

// httpServer builds the listener's server. Header timeout guards against
// slowloris. Read/Write are left open: NAR uploads/downloads are large and
// legitimately slow. The idle timeout outlasts every proxy's reuse window: a
// proxy that sends a request down a connection we just closed gets a reset
// instead of a response, which Cloudflare reports as a 520 and the push client
// as a failed chunk upload.
const maxHeaderBytes = 64 << 10

func (s *Server) httpServer() *http.Server {
	return &http.Server{
		MaxHeaderBytes:    maxHeaderBytes,
		Addr:              s.cfg.Listen,
		Handler:           s.middleware(s.Handler()),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       cloudflareProxyIdle + time.Minute,
		ConnState:         s.metrics.trackConn,
		ErrorLog:          log.Default(),
	}
}

// uiLocale is the language to render this request in: the signed-in user's
// saved preference, else what the browser asked for, else English.
//
// ponytail: one extra currentUser (a session hit plus a user row) per admin
// request. Human-paced traffic, so it stays cheaper than caching it; if the
// admin ever gets hot, memoize the session→user lookup instead.
func (s *Server) uiLocale(r *http.Request) string {
	if u := s.currentUser(r); u != nil && u.Locale != "" {
		return u.Locale
	}
	return views.MatchLocale(r.Header.Get(api.HeaderAcceptLanguage))
}

// isAdminPage reports whether this is a plain GET of an admin page — the only
// responses short-lived caching is meant for. The status poller's JSON is
// excluded by asking for it with `cache: 'no-store'` at the call site.
func isAdminPage(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.HasPrefix(r.URL.Path, views.RouteAdmin)
}

// requestLog writes the finished-request line. Healthy requests (2xx/3xx) go
// to out, so a stderr capture holds only failures: 4xx, 5xx and panics go to
// errs, and neither kind of failure is ever suppressed. quiet drops the
// healthy fast lines. Lines collect in memory and reach their stream in one
// write per flush interval, because a write per request was 7% of a core at
// 14k rps; a 5xx or a panic is written through at once, behind whatever its
// stream was still holding, so stderr stays in order.
type requestLog struct {
	out  *lineBuffer
	errs *lineBuffer
}

func newRequestLog(out, errs io.Writer) requestLog {
	return requestLog{
		out:  &lineBuffer{w: out, every: logFlushEvery},
		errs: &lineBuffer{w: errs, every: logFlushEvery},
	}
}

// A request slower than this is worth a line even in quiet mode.
const slowRequest = time.Second

const (
	logFlushEvery = 100 * time.Millisecond
	logFlushBytes = 64 << 10
)

var reqLog = newRequestLog(os.Stdout, os.Stderr)

type lineBuffer struct {
	mu      sync.Mutex
	w       io.Writer
	every   time.Duration
	pending []byte
	armed   bool
}

func (b *lineBuffer) request(method, path string, status int, took time.Duration, through bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = appendRequestLine(b.pending, method, path, status, took)
	if through || len(b.pending) >= logFlushBytes {
		b.flushLocked()
		return
	}
	if !b.armed {
		b.armed = true
		time.AfterFunc(b.every, b.flush)
	}
}

func (b *lineBuffer) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.armed = false
	b.flushLocked()
}

func (b *lineBuffer) flushLocked() {
	if len(b.pending) == 0 {
		return
	}
	_, _ = b.w.Write(b.pending)
	b.pending = b.pending[:0]
}

func (l requestLog) flush() {
	l.out.flush()
	l.errs.flush()
}

// request records one line for a finished request, stream split by severity.
func (l requestLog) request(method, path string, status int, took time.Duration, panicked, quiet bool) {
	failed := panicked || status >= 400
	if quiet && !failed && took <= slowRequest {
		return
	}
	if !failed {
		l.out.request(method, path, status, took, false)
		return
	}
	l.errs.request(method, path, status, took, panicked || status >= 500)
}

// appendRequestLine appends "METHOD PATH STATUS DURATION\n", the line
// log.Printf("%s %s %d %s", method, path, status, took) used to write.
func appendRequestLine(b []byte, method, path string, status int, took time.Duration) []byte {
	b = append(b, method...)
	b = append(b, ' ')
	b = append(b, path...)
	b = append(b, ' ')
	b = strconv.AppendInt(b, int64(status), 10)
	b = append(b, ' ')
	b = appendRoundMillis(b, took.Round(time.Millisecond))
	return append(b, '\n')
}

// appendRoundMillis appends a millisecond-rounded duration byte-for-byte as
// time.Duration.String would print it ("0s", "17ms", "1.05s", "2m1.5s",
// "1h0m3.5s") without building a string on the heap. TestRequestLineFormat
// pins the equality against the real String.
func appendRoundMillis(b []byte, d time.Duration) []byte {
	ns := uint64(d)
	switch {
	case ns == 0:
		return append(b, "0s"...)
	case ns < uint64(time.Second):
		b = strconv.AppendUint(b, ns/uint64(time.Millisecond), 10)
		return append(b, "ms"...)
	}
	sec := ns / uint64(time.Second)
	if sec >= 3600 {
		b = strconv.AppendUint(b, sec/3600, 10)
		b = append(b, 'h')
	}
	if sec >= 60 {
		b = strconv.AppendUint(b, (sec/60)%60, 10)
		b = append(b, 'm')
	}
	b = strconv.AppendUint(b, sec%60, 10)
	if ms := ns % uint64(time.Second) / uint64(time.Millisecond); ms > 0 {
		b = append(b, '.', byte('0'+ms/100), byte('0'+ms/10%10), byte('0'+ms%10))
		for b[len(b)-1] == '0' {
			b = b[:len(b)-1]
		}
	}
	return append(b, 's')
}

// middleware wraps the mux with panic recovery + request logging.
func (s *Server) middleware(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		// Everything that renders UI gets the viewer's language on its
		// context, where views.T reads it. The binary-cache protocol renders
		// none and is the hot path, so it skips the lookup entirely.
		if !isCacheTraffic(r.URL.Path) {
			r = r.WithContext(views.WithLocale(r.Context(), s.uiLocale(r)))
		}
		// Baseline hardening headers. The admin UI relies on inline scripts and
		// onclick handlers, so script/style stay 'unsafe-inline'; the CSP still
		// locks down object/base-uri/frame-ancestors and confines everything
		// else to same-origin, giving a second layer under templ's escaping.
		hdr := w.Header()
		hdr.Set("X-Frame-Options", "DENY")
		hdr.Set("X-Content-Type-Options", "nosniff")
		hdr.Set("Referrer-Policy", "same-origin")
		hdr.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self' 'unsafe-inline'; "+
				"style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
				"object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		if s.secureCookies() {
			hdr.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		// A few seconds of private caching is what the hover-preload spends: the
		// page fetched when the pointer lands on a link has to still be in the
		// browser's cache when the click arrives. Vary: Cookie keeps it honest —
		// every admin POST answers with a flash cookie, so the redirect that
		// follows an action carries a different Cookie header than the preload
		// did and cannot be served the copy taken before the change.
		if isAdminPage(r) {
			hdr.Set(api.HeaderCacheControl, "private, max-age=5")
			hdr.Set(api.HeaderVary, "Cookie")
		}
		lw := &logWriter{ResponseWriter: w, status: http.StatusOK}
		// Resolved up front: a logout has no session left to name by the end.
		var who actor
		if auditable(r) {
			who = s.actor(r)
		}
		defer func() {
			rec := recover()
			if err, _ := rec.(error); rec != nil && !errors.Is(err, http.ErrAbortHandler) {
				log.Printf("panic: %v", rec)
			}
			midResponse := rec != nil && lw.wrote
			if rec != nil && !midResponse {
				http.Error(lw, "internal error", http.StatusInternalServerError)
			}
			elapsed := time.Since(start)
			if isCacheTraffic(r.URL.Path) {
				if isPushAPI(r.URL.Path) {
					s.metrics.pushReq.Add(1)
					s.metrics.pushDurNs.Add(elapsed.Nanoseconds())
				} else {
					s.metrics.reqTotal.Add(1)
					s.metrics.reqDurNs.Add(elapsed.Nanoseconds())
				}
			}
			reqLog.request(r.Method, r.URL.Path, lw.status, elapsed, rec != nil, s.cfg.Logging == config.LoggingQuiet)
			// Activities: successful admin/API mutations only.
			if lw.status < 400 && !midResponse && auditable(r) && (who.name != "" || !needsSession(r.URL.Path)) {
				s.recordAudit(r, who, lw.status, elapsed)
			}
			if midResponse {
				panic(http.ErrAbortHandler)
			}
		}()
		h.ServeHTTP(lw, r)
	})
}

// auditable reports whether a request is an admin/API action worth recording
// as activities. Only mutating methods on the admin UI, JSON API and
// registration count; the high-volume cache protocol and read-only handshakes
// (live password strength `/check`, WebAuthn challenge `/begin`) are excluded.
func auditable(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
	default:
		return false
	}
	p := r.URL.Path
	if strings.HasSuffix(p, "/check") || strings.HasSuffix(p, "/begin") {
		return false
	}
	return isUIPath(p) || strings.HasPrefix(p, "/api/v1/")
}

// needsSession reports whether a mutation is one only a signed-in user can
// make. Turning a visitor away is a redirect, which reads as success, so
// without this anyone could write activity rows. The rest are throttled sign-in
// steps, and API calls that a missing token fails outright.
func needsSession(path string) bool {
	return strings.HasPrefix(path, views.RouteAdmin+"/") && path != views.RouteLogin && !strings.HasPrefix(path, views.RouteLogin+"/")
}

// actor is who a request acts as. A token-driven API call has the token's name
// and no user id, which is how the activities page tells tokens from people.
type actor struct {
	userID int64
	name   string
}

func (s *Server) actor(r *http.Request) actor {
	if u := s.currentUser(r); u != nil {
		return actor{userID: u.ID, name: u.Name}
	}
	if t, ok := s.db.TokenBySecret(extractToken(r), time.Now().Unix()); ok {
		return actor{name: t.Name}
	}
	return actor{}
}

const maxAuditText = 512

func auditText(s string) string {
	return strings.ToValidUTF8(s[:min(len(s), maxAuditText)], "")
}

// recordAudit writes one activity row. Best-effort: a miss is logged, never
// surfaced to the request.
func (s *Server) recordAudit(r *http.Request, who actor, status int, elapsed time.Duration) {
	if err := s.db.Audit(store.AuditEntry{
		UserID: who.userID, Actor: who.name, Method: r.Method, Path: auditText(r.URL.Path), Status: status,
		IP: auditText(s.clientIP(r)), UserAgent: auditText(r.UserAgent()), DurationMs: elapsed.Milliseconds(),
	}); err != nil {
		log.Printf("audit: %v", err)
	}
}

// devEvents is a keepalive-only SSE stream for the dev reload script (see
// devReloadScript in layout.templ). Registered only under XILO_DEV.
func devEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(api.HeaderContentType, api.MediaEvents)
	w.Header().Set(api.HeaderCacheControl, "no-cache")
	rc := http.NewResponseController(w)
	fmt.Fprint(w, ": ready\n\n")
	_ = rc.Flush()
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
			fmt.Fprint(w, ": ping\n\n")
			if rc.Flush() != nil {
				return
			}
		}
	}
}

// isCacheTraffic reports whether a request is real binary-cache work (pull
// protocol or push API). Every protocol route lives under /c/, so matching
// the mount is exact — dashboard polling, static assets, monitoring probes
// and scanner junk (/robots.txt, /wp-login.php, …) all stay out of the stats.
func isCacheTraffic(path string) bool {
	return strings.HasPrefix(path, api.BinaryCachePath)
}

// isPushAPI splits the push API off the pull protocol within /c/: pull paths
// have no /api/ segment (a narinfo/nar name is a single path element).
func isPushAPI(path string) bool {
	return strings.Contains(path, "/api/")
}

type logWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *logWriter) WriteHeader(code int) {
	w.status = code
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *logWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *logWriter) ReadFrom(r io.Reader) (int64, error) {
	w.wrote = true
	return io.Copy(w.ResponseWriter, r)
}

// Flush/Unwrap so streaming NAR responses and zstd flushing still work.
func (w *logWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Audit pruning runs on its own schedule, independent of the chunk sweeper, so
// the activity list stays bounded even when gc.interval is unset. Deliberately gentle:
// it deletes in small batches with a pause between each, so the single writer
// goroutine is free for real traffic almost all the time — pruning never
// competes with a push or an admin action for the write lock.
const (
	auditPruneEvery = 6 * time.Hour          // how often to drain expired rows
	auditPruneBatch = 200                    // rows per write transaction
	auditPrunePause = 500 * time.Millisecond // yield between batches
)

// startAuditPrune launches the low-priority activity pruner if
// gc.audit_retention is set (default one year).
func (s *Server) startAuditPrune(ctx context.Context) {
	ret := s.gcPolicy.AuditRetention
	if ret <= 0 {
		return
	}
	log.Printf("audit: pruning entries older than %s every %s", ret, auditPruneEvery)
	s.background.Go(func() {
		t := time.NewTicker(auditPruneEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.pruneAudit(ctx, ret)
			}
		}
	})
}

// pruneAudit deletes expired activity rows in small paced batches, stopping
// as soon as a batch comes up short (nothing left) or the context is cancelled.
func (s *Server) pruneAudit(ctx context.Context, retention time.Duration) {
	cutoff := time.Now().Add(-retention).Unix()
	var total int64
	for {
		n, err := s.db.PruneAuditBatch(cutoff, auditPruneBatch)
		if err != nil {
			log.Printf("audit: prune: %v", err)
			return
		}
		total += n
		if n < auditPruneBatch { // drained
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(auditPrunePause):
		}
	}
	if total > 0 {
		log.Printf("audit: pruned %d expired entries", total)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" {
		http.Redirect(w, r, views.RouteAdmin, http.StatusFound)
		return
	}
	s.notFoundNegotiated(w, r)
}

// notFoundNegotiated writes a styled 404 for browsers, plain text for API
// clients (nix).
func (s *Server) notFoundNegotiated(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.Header.Get(api.HeaderAccept), api.MediaHTML) {
		s.notFound(w, r)
		return
	}
	http.NotFound(w, r)
}

// handleHealth is a dependency-free readiness probe: it does one cheap DB read.
// ?format=json (or Accept: application/json) returns the machine shape.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	_, err := s.db.ListCaches()
	if wantsJSON(r) {
		status := "ok"
		if err != nil {
			status = "error"
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		jsonOut(w, map[string]any{"status": status, "uptime_seconds": int64(time.Since(s.started).Seconds())})
		return
	}
	if err != nil {
		http.Error(w, "db error", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set(api.HeaderContentType, api.MediaText)
	w.Write([]byte("ok\n"))
}

// stOf resolves a named storage backend, falling back to "default" so a row
// naming a since-removed backend degrades to the primary instead of a panic.
func (s *Server) stOf(name string) storage.Storage {
	if st, ok := s.sts[name]; ok {
		return st
	}
	return s.sts["default"]
}

// storageNames lists configured backends, default first, rest sorted.
func (s *Server) storageNames() []string {
	names := make([]string, 0, len(s.sts))
	for n := range s.sts {
		if n != s.cfg.DefaultStorage {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return append([]string{s.cfg.DefaultStorage}, names...)
}

// resolveStorage validates a requested backend name ("" = the configured
// default) against the configured set.
func (s *Server) resolveStorage(name string) (string, error) {
	if name == "" {
		name = s.cfg.DefaultStorage
	}
	if _, ok := s.sts[name]; !ok {
		return "", fmt.Errorf("unknown storage backend %q", name)
	}
	return name, nil
}

// cache resolves the /c/{account}/{cache} path segments, writing 404 if unknown.
func (s *Server) cache(w http.ResponseWriter, r *http.Request) (*store.Cache, bool) {
	ref := cacheRef{account: r.PathValue(api.ParamAccount), name: r.PathValue(api.ParamCache)}
	c, err := s.cacheRows.through(s.db, ref, unitWeight, func() (*store.Cache, error) {
		return s.db.GetCache(r.Context(), ref.account, ref.name)
	})
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "no such cache", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		cacheInternal(w, r, err)
		return nil, false
	}
	// A suspended account serves nothing. Checked here because every
	// binary-cache handler comes through this resolver, so the rule cannot be
	// missed by a handler added later.
	if c.Status == store.StatusSuspended {
		http.Error(w, "account suspended", http.StatusForbidden)
		return nil, false
	}
	return c, true
}
