// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"gvisor.dev/gvisor/pkg/tcpip"
	"tailscale.com/ipn/ipnstate"
)

// A proxied connection counts once, both byte directions land while it is
// open, the active gauge returns to zero on close, and a reset counts as
// failed.
func TestMetricsCountTCP(t *testing.T) {
	const size = 64 << 10
	port := tcpEchoServer(t)
	n := newTestNet(t, 1280, localDial)
	m := n.reg.metricsFor("test")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := n.dialTCP(ctx, n.peer, port)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	go func() { _, _ = c.Write(make([]byte, size)) }()
	if _, err := io.ReadFull(c, make([]byte, size)); err != nil {
		t.Fatalf("read back: %v", err)
	}
	// every byte came back, so both directions are fully counted before close
	if got := m.traffic(); got.TCPConns != 1 || got.TCPActive != 1 || got.TCPBytesOut != size || got.TCPBytesIn != size {
		t.Fatalf("open connection: %+v, want 1 conn, 1 active, %d bytes each way", got, size)
	}
	if got := m.traffic(); got.PacketsOut == 0 || got.PacketsIn == 0 {
		t.Errorf("packets: %d out / %d in, want both counted", got.PacketsOut, got.PacketsIn)
	}
	c.Close()
	for deadline := time.Now().Add(3 * time.Second); m.tcpActive.Load() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("tcp_active did not return to 0 after close")
		}
	}

	if c, err := n.dialTCP(ctx, tcpip.AddrFrom4([4]byte{198, 18, 1, 99}), 80); err == nil {
		c.Close()
		t.Fatal("connect to unallocated synthetic IP succeeded")
	}
	if got := m.traffic(); got.TCPFailed != 1 || got.TCPConns != 1 {
		t.Fatalf("after a reset: %+v, want 1 failed and still 1 conn", got)
	}
}

func TestMetricsCountDNS(t *testing.T) {
	reg := newDomainTestReg(t)
	ds := &dnsServer{reg: reg, upstream: "127.0.0.1:1"} // nothing listens: forwarded and failed
	for _, name := range []string{"my-server.lan.", "ghost.tail523555.ts.net.", "example.com."} {
		q := new(dns.Msg)
		q.SetQuestion(name, dns.TypeA)
		ds.ServeDNS(&recorder{}, q)
	}
	got := reg.metricsFor("skynet").traffic()
	if got.DNSAnswered != 1 || got.DNSNXDomain != 1 {
		t.Errorf("skynet dns: %d answered / %d nxdomain, want 1 / 1", got.DNSAnswered, got.DNSNXDomain)
	}
	if f, failed := reg.dnsForwarded.Load(), reg.dnsUpstreamFailed.Load(); f != 1 || failed != 1 {
		t.Errorf("upstream: %d forwarded / %d failed, want 1 / 1", f, failed)
	}
}

// Counters are keyed by tailnet name, so an in-place restart — which replaces
// the Tailnet — keeps them and counts as another start.
func TestMetricsSurviveRestart(t *testing.T) {
	d, _, _ := syncDaemon(t)
	m := d.reg.metricsFor("dev")
	if m.starts.Load() != 1 || m.startedAt.Load() == 0 {
		t.Fatalf("after boot: %d starts, started_at %d", m.starts.Load(), m.startedAt.Load())
	}
	m.tcpConns.Add(5)
	m.health.Store(&healthJSON{Online: true})

	if err := d.restartTailnet("dev"); err != nil {
		t.Fatal(err)
	}
	if m != d.reg.metricsFor("dev") || m.starts.Load() != 2 || m.tcpConns.Load() != 5 {
		t.Fatalf("after restart: %d starts, %d conns; want 2 and 5", m.starts.Load(), m.tcpConns.Load())
	}
	if m.health.Load() != nil {
		t.Error("the watchdog's verdict on the old instance outlived the restart")
	}
}

// A step records what the counters gained since the last one, oldest first;
// time the daemon slept through becomes empty steps; the ring keeps the
// newest historyLen.
func TestHistory(t *testing.T) {
	reg, err := newRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	m := reg.metricsFor("dev")
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	eq := func(what string, got []int64, want ...int64) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s = %v, want %v", what, got, want)
		}
	}

	m.tcpOut.Add(1000)
	m.pktsOut.Add(10)
	m.tcpConns.Add(2)
	m.tcpFailed.Add(1)
	m.tcpActive.Add(2)
	reg.stepHistory(t0)
	m.tcpOut.Add(500)
	m.udpOut.Add(100)
	m.tcpActive.Add(-1)
	reg.stepHistory(t0.Add(historyStep))

	h, ok := reg.historyOf("DEV")
	if !ok || h.StepSeconds != 10 || !h.End.Equal(t0.Add(historyStep)) {
		t.Fatalf("history = %+v, %v", h, ok)
	}
	eq("bytes_out", h.BytesOut, 1000, 600)
	eq("packets_out", h.PacketsOut, 10, 0)
	eq("opened", h.Opened, 2, 0)
	eq("failed", h.Failed, 1, 0)
	eq("open", h.Open, 2, 1) // a gauge: the value, not a delta

	// the lid was closed for five steps: four empty ones, then the real one
	reg.metricsFor("lab").tcpOut.Add(7)
	reg.stepHistory(t0.Add(6 * historyStep))
	h, _ = reg.historyOf("dev")
	eq("dev after a gap", h.BytesOut, 1000, 600, 0, 0, 0, 0, 0)
	h, _ = reg.historyOf("lab")
	eq("lab, new since the gap", h.BytesOut, 7)
	h, _ = reg.historyOf("")
	eq("totals", h.BytesOut, 1000, 600, 0, 0, 0, 0, 7)

	if _, ok := reg.historyOf("nope"); ok || len(reg.metrics) != 2 {
		t.Errorf("unknown tailnet: ok=%v, %d entries; a lookup must not create one", ok, len(reg.metrics))
	}

	for i := range historyLen {
		m.tcpOut.Add(int64(i + 1))
		reg.stepHistory(t0.Add(time.Duration(7+i) * historyStep))
	}
	h, _ = reg.historyOf("dev")
	if len(h.BytesOut) != historyLen || h.BytesOut[0] != 1 || h.BytesOut[historyLen-1] != historyLen {
		t.Errorf("ring: %d steps, first %d, last %d; want %d, 1, %d", len(h.BytesOut), h.BytesOut[0], h.BytesOut[len(h.BytesOut)-1], historyLen, historyLen)
	}
}

func TestMetricsHistoryEndpoint(t *testing.T) {
	d, _ := stubDaemon(t)
	rec := doReq(t, d, "GET", "/metrics/history", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"step_seconds":10`) || !strings.Contains(rec.Body.String(), `"bytes_out":[]`) {
		t.Fatalf("history before the first step = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, d, "GET", "/metrics/history?tailnet=nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("history of an unknown tailnet = %d, want 404", rec.Code)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	d, _ := stubDaemon(t)
	d.dnsUpstream = "192.0.2.1:53"
	d.reg.metricsFor("dev").tcpConns.Add(3)
	d.reg.metricsFor("gone").tcpConns.Add(4) // stopped since: in the totals, not in the list
	d.reg.allocate("dev", "db.tail523555.ts.net")

	rec := doReq(t, d, "GET", "/metrics", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics = %d %s", rec.Code, rec.Body.String())
	}
	var m metricsJSON
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Tailnets) != 1 || m.Tailnets[0].Name != "dev" {
		t.Fatalf("tailnets = %+v, want only dev", m.Tailnets)
	}
	if tn := m.Tailnets[0]; tn.TCPConns != 3 || tn.IPsUsed != 1 || tn.IPsTotal != 254 {
		t.Errorf("dev: %d conns, %d/%d ips; want 3 and 1/254", tn.TCPConns, tn.IPsUsed, tn.IPsTotal)
	}
	if m.Totals.TCPConns != 7 {
		t.Errorf("totals: %d conns, want 7", m.Totals.TCPConns)
	}
	if dm := m.Daemon; dm.PID == 0 || dm.GoVersion == "" || dm.StartedAt.IsZero() || dm.DNSUpstream != "192.0.2.1:53" {
		t.Errorf("daemon info incomplete: %+v", dm)
	}
	// a stub tailnet was never started or probed: no zero time, no empty objects
	for _, absent := range []string{"0001-01-01", `"health"`, `"node"`} {
		if strings.Contains(rec.Body.String(), absent) {
			t.Errorf("reply contains %s:\n%s", absent, rec.Body.String())
		}
	}
}

func TestNodeInfo(t *testing.T) {
	expiry := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	direct, relayed, idle, exit := peer("n1", "a.x.ts.net.", "100.64.0.1"), peer("n2", "b.x.ts.net.", "100.64.0.2"), peer("n3", "c.x.ts.net.", "100.64.0.3"), peer("n4", "se.mullvad.ts.net.", "100.64.0.4")
	direct.Active, direct.CurAddr = true, "192.0.2.7:41641"
	relayed.Active, relayed.Relay = true, "fra"
	exit.Active = true
	st := mkStatus(direct, relayed, idle, exit)
	st.Self = &ipnstate.PeerStatus{Relay: "ams", KeyExpiry: &expiry}
	st.Health = []string{"not connected to home DERP region"}

	n := nodeInfo(st)
	if n.DERP != "ams" || !n.KeyExpiry.Equal(expiry) || len(n.Warnings) != 1 {
		t.Errorf("self: %+v", n)
	}
	if n.PeersActive != 2 || n.PeersDirect != 1 {
		t.Errorf("peers: %d active / %d direct, want 2 / 1 (idle and Mullvad peers excluded)", n.PeersActive, n.PeersDirect)
	}
}

func TestFormatMetrics(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	out := formatMetrics(metricsJSON{
		Daemon: daemonMetricsJSON{UptimeSeconds: 51*3600 + 5, PID: 42, Build: "5e68ba2", GoVersion: "go1.27.3", HeapBytes: 1536, DNSUpstream: "192.0.2.1:53", DNSForwarded: 9, HostsRewrites: 1},
		Totals: trafficJSON{TCPConns: 7},
		Tailnets: []tailnetMetricsJSON{
			{
				Name: "skynet", State: "Running", StartedAt: now.Add(-time.Hour), UptimeSeconds: 3600, Starts: 3, WatchdogRestarts: 1,
				Health:      &healthJSON{CheckedAt: now.Add(-10 * time.Second), OfflineSince: now.Add(-2 * time.Minute), Reason: "datapath probe failed"},
				Node:        &nodeJSON{DERP: "fra", KeyExpiry: now.Add(89 * 24 * time.Hour), PeersActive: 4, PeersDirect: 3, Warnings: []string{"clock skew"}},
				IPsUsed:     14,
				IPsTotal:    254,
				trafficJSON: trafficJSON{TCPActive: 2, TCPConns: 5, TCPBytesIn: 3 << 20},
			},
			{Name: "lab", State: "NeedsLogin", Health: &healthJSON{Online: true, CheckedAt: now.Add(-12 * time.Second)}, Node: &nodeJSON{}},
		},
	}, now)
	for _, want := range []string{
		"ts-multinet — up 2d3h, pid 42, build 5e68ba2, go1.27.3\n",
		"1.5 KiB heap",
		"1 hosts-file rewrite\n",
		"9 dns queries forwarded to 192.0.2.1:53, 0 failed",
		"skynet — Running, up 1h0m0s (3 starts, 1 forced by the watchdog)",
		"OFFLINE for 2m0s — datapath probe failed",
		"derp fra, key expires in 89d0h, 4 active peers (3 direct)",
		"warning   clock skew",
		"2 active / 5 total / 0 failed, 0 B out / 3.0 MiB in",
		"packets   0 out / 0 in",
		"14 / 254 synthetic addresses used",
		"lab — NeedsLogin\n",
		"online, checked 12s ago",
		"derp ?, key does not expire, 0 active peers",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics output missing %q:\n%s", want, out)
		}
	}
}
