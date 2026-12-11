// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/ipn/ipnstate"
)

// tailnetMetrics is one tailnet's counters since the daemon started. They
// live in the registry keyed by name — not on the Tailnet — because an
// in-place restart (watchdog or manual) replaces the Tailnet and its
// forwarder, and counters that reset with it would hide exactly the restarts
// worth seeing.
type tailnetMetrics struct {
	starts           atomic.Int64 // successful starts: boot, enable, restart, cidr/tun change
	watchdogRestarts atomic.Int64 // restarts the health watchdog forced
	startedAt        atomic.Int64 // unix nanos of the latest start

	tcpConns, tcpActive, tcpFailed atomic.Int64 // failed: reset before accept (no mapping, resolve or dial failure)
	tcpOut, tcpIn                  atomic.Int64 // bytes host → tailnet, tailnet → host
	udpFlows, udpActive, udpFailed atomic.Int64 // failed: a mapped host that could not be resolved or dialed
	udpOut, udpIn                  atomic.Int64
	pktsOut, pktsIn                atomic.Int64 // IP packets read from the TUN, written to it
	pings, pongs                   atomic.Int64 // ICMP echo requests for a mapped host; those the peer answered
	dnsAnswered, dnsNXDomain       atomic.Int64

	health atomic.Pointer[healthJSON] // the watchdog's latest verdict; nil until it has probed this instance
	hist   history                    // the last hour, for the graphs
}

// trafficJSON is the datapath counters of one tailnet, or of all of them
// summed. *_active are gauges; everything else only grows.
type trafficJSON struct {
	TCPConns    int64 `json:"tcp_conns"`     // accepted and proxied
	TCPActive   int64 `json:"tcp_active"`    // open right now
	TCPFailed   int64 `json:"tcp_failed"`    // reset: no mapping, resolve or dial failure
	TCPBytesOut int64 `json:"tcp_bytes_out"` // host → tailnet
	TCPBytesIn  int64 `json:"tcp_bytes_in"`  // tailnet → host
	UDPFlows    int64 `json:"udp_flows"`
	UDPActive   int64 `json:"udp_active"`
	UDPFailed   int64 `json:"udp_failed"`
	UDPBytesOut int64 `json:"udp_bytes_out"`
	UDPBytesIn  int64 `json:"udp_bytes_in"`
	PacketsOut  int64 `json:"packets_out"`  // IP packets read from the TUN (host → tailnet)
	PacketsIn   int64 `json:"packets_in"`   // written to it
	Pings       int64 `json:"pings"`        // ICMP echo requests for a mapped host
	Pongs       int64 `json:"pongs"`        // of those, answered by the peer
	DNSAnswered int64 `json:"dns_answered"` // queries answered from this tailnet
	DNSNXDomain int64 `json:"dns_nxdomain"` // misses under its MagicDNS suffix
}

func (m *tailnetMetrics) traffic() trafficJSON {
	return trafficJSON{
		TCPConns: m.tcpConns.Load(), TCPActive: m.tcpActive.Load(), TCPFailed: m.tcpFailed.Load(),
		TCPBytesOut: m.tcpOut.Load(), TCPBytesIn: m.tcpIn.Load(),
		UDPFlows: m.udpFlows.Load(), UDPActive: m.udpActive.Load(), UDPFailed: m.udpFailed.Load(),
		UDPBytesOut: m.udpOut.Load(), UDPBytesIn: m.udpIn.Load(),
		PacketsOut: m.pktsOut.Load(), PacketsIn: m.pktsIn.Load(),
		Pings: m.pings.Load(), Pongs: m.pongs.Load(),
		DNSAnswered: m.dnsAnswered.Load(), DNSNXDomain: m.dnsNXDomain.Load(),
	}
}

func (t *trafficJSON) add(o trafficJSON) {
	t.TCPConns += o.TCPConns
	t.TCPActive += o.TCPActive
	t.TCPFailed += o.TCPFailed
	t.TCPBytesOut += o.TCPBytesOut
	t.TCPBytesIn += o.TCPBytesIn
	t.UDPFlows += o.UDPFlows
	t.UDPActive += o.UDPActive
	t.UDPFailed += o.UDPFailed
	t.UDPBytesOut += o.UDPBytesOut
	t.UDPBytesIn += o.UDPBytesIn
	t.PacketsOut += o.PacketsOut
	t.PacketsIn += o.PacketsIn
	t.Pings += o.Pings
	t.Pongs += o.Pongs
	t.DNSAnswered += o.DNSAnswered
	t.DNSNXDomain += o.DNSNXDomain
}

// metricsFor returns a tailnet's counters, creating them on first use. They
// are never dropped: stopTailnet's remove() leaves them alone so a restart
// keeps counting. A nil registry (forwarder tests) gets a throwaway set.
func (r *registry) metricsFor(tailnet string) *tailnetMetrics {
	if r == nil {
		return &tailnetMetrics{}
	}
	tailnet = strings.ToLower(tailnet)
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.metrics[tailnet]
	if m == nil {
		m = &tailnetMetrics{}
		r.metrics[tailnet] = m
	}
	return m
}

// trafficTotals sums every tailnet seen since the daemon started — stopped
// ones included, so the totals never run backwards.
func (r *registry) trafficTotals() trafficJSON {
	r.mu.Lock()
	defer r.mu.Unlock()
	var t trafficJSON
	for _, m := range r.metrics {
		t.add(m.traffic())
	}
	return t
}

// pool reports how many synthetic IPs a running tailnet has handed out and
// how many its range holds; a full pool is why a selection stops resolving.
func (r *registry) pool(tailnet string) (used, total int) {
	tailnet = strings.ToLower(tailnet)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.entries {
		if e.name == tailnet {
			return int(e.alloc.next) - 1, max(int(e.alloc.size)-2, 0) // .0 and broadcast are never handed out
		}
	}
	return 0, 0
}

const (
	historyStep = 10 * time.Second
	historyLen  = 360 // an hour of historyStep buckets
)

// histPoint is one historyStep of traffic: what the counters gained during
// the step, and how many connections were open when it ended.
type histPoint struct {
	bytesOut, bytesIn, pktsOut, pktsIn, opened, failed, open int64
}

// history is a ring of the last historyLen steps. Only stepHistory writes.
type history struct {
	mu   sync.Mutex
	prev trafficJSON // the counters when the last step closed
	buf  [historyLen]histPoint
	n    int // steps recorded so far; the ring holds the last min(n, historyLen)
}

// record closes one step: gap empty steps first (time the daemon slept
// through), then what the counters gained since the previous record.
func (h *history) record(now trafficJSON, gap int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n == 0 {
		gap = 0 // nothing recorded before the gap: no timeline to keep honest
	}
	for range gap {
		h.buf[h.n%historyLen] = histPoint{}
		h.n++
	}
	p := h.prev
	h.buf[h.n%historyLen] = histPoint{
		bytesOut: now.TCPBytesOut + now.UDPBytesOut - p.TCPBytesOut - p.UDPBytesOut,
		bytesIn:  now.TCPBytesIn + now.UDPBytesIn - p.TCPBytesIn - p.UDPBytesIn,
		pktsOut:  now.PacketsOut - p.PacketsOut,
		pktsIn:   now.PacketsIn - p.PacketsIn,
		opened:   now.TCPConns + now.UDPFlows - p.TCPConns - p.UDPFlows,
		failed:   now.TCPFailed + now.UDPFailed - p.TCPFailed - p.UDPFailed,
		open:     now.TCPActive + now.UDPActive,
	}
	h.n++
	h.prev = now
}

// historyJSON is the /metrics/history reply: up to an hour in step_seconds
// buckets, oldest first, the newest ending at end. Every series but open is
// a count per step — divide by step_seconds for a rate.
type historyJSON struct {
	StepSeconds int       `json:"step_seconds"`
	End         time.Time `json:"end,omitzero"` // absent until the first step closes
	BytesOut    []int64   `json:"bytes_out"`    // host → tailnet, TCP and UDP payload
	BytesIn     []int64   `json:"bytes_in"`
	PacketsOut  []int64   `json:"packets_out"` // IP packets read from the TUN
	PacketsIn   []int64   `json:"packets_in"`  // written to it
	Opened      []int64   `json:"opened"`      // TCP connections and UDP flows proxied
	Failed      []int64   `json:"failed"`      // refused: no mapping, resolve or dial failure
	Open        []int64   `json:"open"`        // open when the step ended
}

func (h *history) json(end time.Time) historyJSON {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := min(h.n, historyLen)
	out := historyJSON{
		StepSeconds: int(historyStep / time.Second), End: end,
		BytesOut: make([]int64, n), BytesIn: make([]int64, n),
		PacketsOut: make([]int64, n), PacketsIn: make([]int64, n),
		Opened: make([]int64, n), Failed: make([]int64, n), Open: make([]int64, n),
	}
	for i := range n {
		p := h.buf[(h.n-n+i)%historyLen]
		out.BytesOut[i], out.BytesIn[i] = p.bytesOut, p.bytesIn
		out.PacketsOut[i], out.PacketsIn[i] = p.pktsOut, p.pktsIn
		out.Opened[i], out.Failed[i], out.Open[i] = p.opened, p.failed, p.open
	}
	return out
}

// recordHistory closes one history step per historyStep until ctx ends.
func (r *registry) recordHistory(ctx context.Context) {
	tick := time.NewTicker(historyStep)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			r.stepHistory(time.Now())
		}
	}
}

// stepHistory closes a step for every tailnet and for the totals. The ticker
// stands still while the host is suspended, so wall-clock time it skipped is
// filled with empty steps — otherwise the hour before a lid-close would read
// as the last few minutes.
func (r *registry) stepHistory(now time.Time) {
	now = now.Round(0) // wall clock only: the monotonic reading stops during suspend
	r.mu.Lock()
	gap := 0
	if !r.histEnd.IsZero() {
		gap = min(max(int((now.Sub(r.histEnd)+historyStep/2)/historyStep)-1, 0), historyLen)
	}
	r.histEnd = now
	var total trafficJSON
	for _, m := range r.metrics {
		t := m.traffic()
		m.hist.record(t, gap)
		total.add(t)
	}
	r.mu.Unlock()
	r.totalHist.record(total, gap)
}

// historyOf returns one tailnet's history, or every tailnet summed for "".
// It never creates an entry: the name arrives straight from a query string.
func (r *registry) historyOf(tailnet string) (historyJSON, bool) {
	r.mu.Lock()
	end, h := r.histEnd, &r.totalHist
	if tailnet != "" {
		m := r.metrics[strings.ToLower(tailnet)]
		if m == nil {
			r.mu.Unlock()
			return historyJSON{}, false
		}
		h = &m.hist
	}
	r.mu.Unlock()
	return h.json(end), true
}

func (d *Daemon) handleMetricsHistory(w http.ResponseWriter, r *http.Request) {
	h, ok := d.reg.historyOf(r.URL.Query().Get("tailnet"))
	if !ok {
		writeErr(w, http.StatusNotFound, "no traffic recorded for that tailnet")
		return
	}
	writeJSON(w, h)
}

// countReader adds every byte read to n, so a long-lived connection shows
// its traffic while it is open (io.Copy's own count only lands at close).
type countReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// healthJSON is the watchdog's latest verdict on a tailnet (one per healthTick).
type healthJSON struct {
	Online       bool      `json:"online"`
	CheckedAt    time.Time `json:"checked_at"`
	OfflineSince time.Time `json:"offline_since,omitzero"`
	Reason       string    `json:"reason,omitempty"` // which half of the probe failed, plus tsnet's own warnings
}

// nodeJSON is what a tailnet's own node reports about itself.
type nodeJSON struct {
	DERP        string    `json:"derp,omitempty"`      // home relay region
	KeyExpiry   time.Time `json:"key_expiry,omitzero"` // absent: key expiry is disabled for this node
	Warnings    []string  `json:"warnings,omitempty"`  // tsnet health warnings
	PeersActive int       `json:"peers_active"`        // peers with traffic in the last couple of minutes
	PeersDirect int       `json:"peers_direct"`        // of those, on a direct path — the rest are relayed
}

// nodeInfo extracts nodeJSON from a status. Mullvad exits are shared transit,
// not peers — the same filter `status` and `peers` apply.
func nodeInfo(st *ipnstate.Status) *nodeJSON {
	n := &nodeJSON{Warnings: st.Health}
	if st.Self != nil {
		n.DERP = st.Self.Relay
		if st.Self.KeyExpiry != nil {
			n.KeyExpiry = *st.Self.KeyExpiry
		}
	}
	for _, p := range st.Peer {
		if !p.Active || isMullvad(p.DNSName) {
			continue
		}
		n.PeersActive++
		if p.CurAddr != "" {
			n.PeersDirect++
		}
	}
	return n
}

type daemonMetricsJSON struct {
	StartedAt         time.Time `json:"started_at"`
	UptimeSeconds     int64     `json:"uptime_seconds"`
	PID               int       `json:"pid"`
	Build             string    `json:"build,omitempty"` // VCS revision, "+dirty" when built from a modified tree
	GoVersion         string    `json:"go_version"`
	TailscaleVersion  string    `json:"tailscale_version,omitempty"`
	Goroutines        int       `json:"goroutines"`
	HeapBytes         uint64    `json:"heap_bytes"`             // live Go heap
	SysBytes          uint64    `json:"sys_bytes"`              // memory obtained from the OS
	HostsRewrites     int64     `json:"hosts_rewrites"`         // times the hosts block actually changed
	DNSUpstream       string    `json:"dns_upstream,omitempty"` // effective resolver for non-tailnet names
	DNSForwarded      int64     `json:"dns_forwarded"`          // queries passed to it
	DNSUpstreamFailed int64     `json:"dns_upstream_failed"`    // of those, unanswered (the client saw SERVFAIL)
}

type tailnetMetricsJSON struct {
	Name             string      `json:"name"`
	State            string      `json:"state"`
	StartedAt        time.Time   `json:"started_at,omitzero"` // this instance; a restart resets it
	UptimeSeconds    int64       `json:"uptime_seconds"`
	Starts           int64       `json:"starts"`            // since the daemon started
	WatchdogRestarts int64       `json:"watchdog_restarts"` // of those, forced by the health watchdog
	Health           *healthJSON `json:"health,omitempty"`  // absent until the watchdog's first pass
	Node             *nodeJSON   `json:"node,omitempty"`    // absent when the node's status is unavailable
	IPsUsed          int         `json:"ips_used"`          // synthetic addresses handed out
	IPsTotal         int         `json:"ips_total"`
	trafficJSON
}

// metricsJSON is the /metrics reply. Counters are since the daemon started
// and survive tailnet restarts. Tailnets lists the ones currently started;
// Totals also carries tailnets stopped since.
type metricsJSON struct {
	Daemon   daemonMetricsJSON    `json:"daemon"`
	Totals   trafficJSON          `json:"totals"`
	Tailnets []tailnetMetricsJSON `json:"tailnets"`
}

// buildInfo reads the binary's VCS revision and linked tailscale version from
// the module info `go build` embeds — no ldflags to keep in sync.
var buildInfo = sync.OnceValues(func() (build, tailscale string) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "", ""
	}
	dirty := false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			build = s.Value[:min(len(s.Value), 12)]
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if build != "" && dirty {
		build += "+dirty"
	}
	for _, d := range bi.Deps {
		if d.Path == "tailscale.com" {
			tailscale = d.Version
		}
	}
	return build, tailscale
})

func (d *Daemon) handleMetrics(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	build, tsVersion := buildInfo()
	now := time.Now()
	live := d.liveTailnets()
	out := metricsJSON{
		Daemon: daemonMetricsJSON{
			StartedAt: d.started, UptimeSeconds: int64(now.Sub(d.started).Seconds()),
			PID: os.Getpid(), Build: build, GoVersion: runtime.Version(), TailscaleVersion: tsVersion,
			Goroutines: runtime.NumGoroutine(), HeapBytes: ms.HeapAlloc, SysBytes: ms.Sys,
			HostsRewrites: d.hostsRewrites.Load(),
			DNSUpstream:   d.dnsUpstream, DNSForwarded: d.reg.dnsForwarded.Load(), DNSUpstreamFailed: d.reg.dnsUpstreamFailed.Load(),
		},
		Totals:   d.reg.trafficTotals(),
		Tailnets: make([]tailnetMetricsJSON, 0, len(live)),
	}
	for _, tn := range live {
		m := d.reg.metricsFor(tn.conf.Name)
		state, _ := tn.status()
		tm := tailnetMetricsJSON{
			Name: tn.conf.Name, State: state,
			Starts: m.starts.Load(), WatchdogRestarts: m.watchdogRestarts.Load(),
			Health: m.health.Load(), trafficJSON: m.traffic(),
		}
		if ns := m.startedAt.Load(); ns != 0 {
			tm.StartedAt = time.Unix(0, ns)
			tm.UptimeSeconds = int64(now.Sub(tm.StartedAt).Seconds())
		}
		tm.IPsUsed, tm.IPsTotal = d.reg.pool(tn.conf.Name)
		// lc is nil only in tests: stubbed tailnets have no tsnet client.
		if tn.lc != nil {
			if st, err := tn.lc.Status(r.Context()); err == nil {
				tm.Node = nodeInfo(st)
			}
		}
		out.Tailnets = append(out.Tailnets, tm)
	}
	writeJSON(w, out)
}
