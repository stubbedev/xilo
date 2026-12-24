package server

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stubbedev/xilo/internal/api"
	"github.com/stubbedev/xilo/internal/config"
	"github.com/stubbedev/xilo/internal/store"
)

func savedPeak(t *testing.T, db *store.DB, from int64) store.MetricMinute {
	t.Helper()
	rows, err := db.MetricRange(from, time.Now().Unix()+1)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("no metrics minute was saved")
	}
	var peak store.MetricMinute
	for _, r := range rows {
		peak.Req, peak.Lat, peak.Bps = max(peak.Req, r.Req), max(peak.Lat, r.Lat), max(peak.Bps, r.Bps)
	}
	return peak
}

func TestSamplerSavesTheOpenMinuteAndARestartKeepsIt(t *testing.T) {
	const egress = 1 << 20
	s, db, _ := newTestServerCfg(t, nil)
	c := must(db.CreateCache("default", "c", true, 40))
	from := time.Now().Unix() / 60 * 60
	s.metrics.reqTotal.Add(100)
	s.metrics.reqDurNs.Add(int64(time.Second))
	s.metrics.narBytes.Add(egress)
	s.addEgress(c.AccountID, egress)

	var want store.MetricMinute
	for run := range 3 {
		ctx, stop := context.WithCancel(t.Context())
		s.startStatusSampler(ctx)
		stop()
		s.Close()

		got := savedPeak(t, db, from)
		if run == 0 {
			want = got
			if want.Req == 0 || want.Lat == 0 || want.Bps == 0 {
				t.Fatalf("saved minute %+v lacks the traffic before shutdown", want)
			}
		}
		if got != want {
			t.Fatalf("after restart %d the saved peaks are %+v, want %+v", run, got, want)
		}
		if got := db.AccountEgress(c.AccountID, store.EgressMonth(time.Now())); got != egress {
			t.Fatalf("after restart %d egress = %d, want %d", run, got, egress)
		}
		s = must(New(s.cfg, db, s.sts))
		if got := s.metrics.reqTotal.Load(); got != 100 {
			t.Fatalf("after restart %d requests = %d, want 100", run, got)
		}
	}
}

func TestShutdownSavesTheRequestsItDrained(t *testing.T) {
	ln := must(net.Listen("tcp", "127.0.0.1:0"))
	addr := ln.Addr().String()
	ln.Close()
	s, db, _ := newTestServerCfg(t, func(cfg *config.Config) { cfg.Listen = addr })
	must(db.CreateCache("default", "c", true, 40))
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- s.RunContext(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	var conn net.Conn
	for conn == nil {
		var err error
		if conn, err = net.Dial("tcp", addr); err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("server never listened: %v", err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST "+api.Link(api.RouteMissingPaths, "default", "c")+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\nExpect: 100-continue\r\nContent-Length: 2\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	const readingBody = "HTTP/1.1 100 Continue\r\n\r\n"
	reply := make([]byte, len(readingBody))
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != readingBody {
		t.Fatalf("reply %q (%v), want the handler to wait for the body", reply, err)
	}
	stop()
	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(conn, "{}"); err != nil {
		t.Fatal(err)
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	if n := must(New(s.cfg, db, s.sts)).metrics.pushReq.Load(); n != 1 {
		t.Fatalf("push requests after the restart = %d, want 1", n)
	}
}
