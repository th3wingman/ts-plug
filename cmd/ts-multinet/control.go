// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

// probeTimeout bounds each per-port reachability check.
const probeTimeout = 1500 * time.Millisecond

// Self-heal watchdog cadence. tsnet normally reconnects on its own after a
// network outage, but a node can get stuck (backend not Running, control-plane
// poll never completing) or its datapath can die — both leave the host dark
// until something restarts the node. A tailnet unseen online for
// unhealthyAfter, or with a dead forwarder, is restarted in place;
// restartCooldown keeps a long outage from thrashing it.
//
// Resume and network switches skip the wait: the network watcher (below)
// detects them directly and runs a forced pass once the link settles — a
// node dark after a resume is exactly the stuck state, and 90s of grace
// there is 90s of avoidable downtime.
const (
	healthTick         = 30 * time.Second
	unhealthyAfter     = 90 * time.Second
	restartCooldown    = 5 * time.Minute
	probeTries         = 3                // random online peers pinged per datapath probe
	healthProbeTimeout = 3 * time.Second  // TSMP pong; longer than the TCP probeTimeout — DERP-relayed pongs take seconds
	forceProbeWait     = 10 * time.Second // forced pass: cold disco after a resume takes seconds to answer a pong

	netWatchTick  = 2 * time.Second  // /proc poll cadence for resume/route events
	suspendJitter = 10 * time.Second // uptime advancing this much past the monotonic clock reads as "was suspended"
	resumeSettle  = 15 * time.Second // wifi reassociation + dhcp after a resume/switch, before the forced pass
)

// tailnetHealth is the watchdog's per-tailnet memory: when it was last online,
// whether it ever was (a node that never connected must not be restarted), and
// when it was last restarted (cooldown). Owned by healthWatch alone.
type tailnetHealth struct {
	lastOnline    time.Time
	everOnline    bool
	lastRestart   time.Time
	offlineReason string    // last logged reason the tailnet read offline; "" while online
	offlineSince  time.Time // first failed probe of the current outage
}

// needsRestart decides whether a tailnet's health warrants an in-place restart.
// A dead forwarder qualifies immediately (cooldown permitting); a node that was
// online before but has not been seen online for unhealthyAfter also qualifies.
// force (a resume or network switch just settled) drops the unhealthyAfter
// wait: a once-online node still dark right after the link came back is not
// going to heal inside the grace period, and waiting it out is pure downtime.
func needsRestart(h *tailnetHealth, forwarderDead bool, now time.Time, force bool) bool {
	if h == nil || now.Sub(h.lastRestart) < restartCooldown {
		return false
	}
	if forwarderDead {
		return true
	}
	if force {
		return h.everOnline
	}
	return h.everOnline && now.Sub(h.lastOnline) > unhealthyAfter
}

// Daemon is the running set of tailnets, queried by the control socket so the
// CLI never has to spin up its own tsnet stacks (which would fight for state
// locks, :53, and authkeys).
type Daemon struct {
	mu        sync.Mutex
	tailnets  []*Tailnet
	reg       *registry
	cfgPath   string
	hostsFile string

	// rt is what syncTailnets needs to start tailnets at runtime. Startup
	// uses the same path, so a boot-time add and an API add are identical.
	// starter is swappable so tests can watch starts/stops without tsnet.
	rt struct {
		ctx        context.Context
		mtu        uint32
		baseDir    string
		rs         *resolvedSync
		starter    func(ctx context.Context, conf TailnetConf, reg *registry, mtu uint32, baseDir string, onRunning func(), rs *resolvedSync) (*Tailnet, error)
		cleanupTUN func(cidr, dev string) // stopTailnet device cleanup; swappable in tests
	}

	// cfgMu serializes config mutations so concurrent control requests
	// can't lose updates; d.mu still guards the tailnet list itself.
	cfgMu sync.Mutex

	// tunRetries marks tailnet names with a busy-TUN background retry in
	// flight, so a second spawn is a no-op. Guarded by d.mu.
	tunRetries map[string]bool

	// peerShorts lists a tailnet's selectable peer short names. A field so
	// control tests can stub the live tsnet status.
	peerShorts func(ctx context.Context, tn *Tailnet) ([]string, error)

	// Click-only posture preview; swappable so tests never read real identifiers.
	postureIdentity func() postureIdentityJSON

	// services is the live advertised-service discovery. A field so control
	// tests can stub the service list the way they stub peerShorts.
	services func(ctx context.Context, tn *Tailnet) (map[tailcfg.ServiceName]tailcfg.ServiceDetails, error)

	// peerTagsByShort lists every non-Mullvad peer's short name and ACL tags —
	// the live data auto-select tag rules are checked against for the control
	// API (mutation notes, forget refusal). A field so tests can stub it.
	peerTagsByShort func(ctx context.Context, tn *Tailnet) (map[string][]string, error)

	// serviceTags maps each advertised service to its host peers' ACL tags
	// (see serviceHostTags) — what tag: rules match services by. A field so
	// tests can stub it; nil means no service carries tags.
	serviceTags func(ctx context.Context, tn *Tailnet, svcs map[tailcfg.ServiceName]tailcfg.ServiceDetails) (map[tailcfg.ServiceName][]string, error)

	// applied snapshots the config file after the last successful apply, so a
	// later manual edit is detectable as drift (the UI then says "reload").
	// Guarded by appliedMu, deliberately independent of cfgMu/d.mu.
	appliedMu    sync.Mutex
	appliedAt    time.Time
	appliedMtime time.Time

	// health is the self-heal watchdog's per-tailnet memory. Written only by
	// healthWatch (one goroutine), so it needs no lock of its own.
	health map[string]*tailnetHealth

	// /metrics runtime info (metrics.go); the per-tailnet counters live in reg.
	started       time.Time
	dnsUpstream   string       // effective upstream resolver, set once by main
	hostsRewrites atomic.Int64 // hosts-block writes that changed the file
}

func newDaemon(nets []*Tailnet, reg *registry, cfgPath, hostsFile string) *Daemon {
	return &Daemon{tailnets: nets, reg: reg, cfgPath: cfgPath, hostsFile: hostsFile, peerShorts: livePeerShorts, services: liveServices, peerTagsByShort: livePeerTagsByShort, serviceTags: liveServiceTags, tunRetries: map[string]bool{}, health: map[string]*tailnetHealth{}, started: time.Now()}
}

// livePeerTagsByShort is the production peerTagsByShort: live status,
// Mullvad exits filtered, tags flattened to plain strings keyed by the
// short names `peers` and selection use. Nil-lc tailnets (tests, parked)
// yield an empty map, never a panic.
func livePeerTagsByShort(ctx context.Context, tn *Tailnet) (map[string][]string, error) {
	if tn == nil || tn.lc == nil {
		return nil, nil
	}
	st, err := tn.lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, p := range st.Peer {
		if isMullvad(p.DNSName) {
			continue
		}
		if s := peerShort(p.DNSName, tn.suffix); s != "" && p.Tags != nil {
			out[s] = p.Tags.AsSlice()
		}
	}
	return out, nil
}

// liveServiceTags is the production serviceTags: live status joined to the
// service VIPs. Nil-lc tailnets yield nothing, same as livePeerTagsByShort.
func liveServiceTags(ctx context.Context, tn *Tailnet, svcs map[tailcfg.ServiceName]tailcfg.ServiceDetails) (map[tailcfg.ServiceName][]string, error) {
	if tn == nil || tn.lc == nil || len(svcs) == 0 {
		return nil, nil
	}
	st, err := tn.lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	return serviceHostTags(st, svcs), nil
}

// svcTagsFor runs the swappable serviceTags. Best effort: a status hiccup
// only means tag: rules match no services this time, the same as a parked
// tailnet — the listing and notes must not fail over it.
func (d *Daemon) svcTagsFor(ctx context.Context, tn *Tailnet, svcs map[tailcfg.ServiceName]tailcfg.ServiceDetails) map[tailcfg.ServiceName][]string {
	if d.serviceTags == nil || tn == nil {
		return nil
	}
	tags, err := d.serviceTags(ctx, tn, svcs)
	if err != nil {
		slog.Warn("service host tags unavailable — tag: rules skip services", "name", tn.conf.Name, "err", err)
		return nil
	}
	return tags
}

// serviceList runs the swappable service discovery, tolerating a parked or
// test-stub tailnet (no lc, no discovery func) as an empty list.
func (d *Daemon) serviceList(ctx context.Context, tn *Tailnet) (map[tailcfg.ServiceName]tailcfg.ServiceDetails, error) {
	if d.services == nil || tn == nil {
		return nil, nil
	}
	return d.services(ctx, tn)
}

// livePeerShorts is the production peerShorts: live status, Mullvad exits
// filtered out, names shortened to what `peers` and selection use.
func livePeerShorts(ctx context.Context, tn *Tailnet) ([]string, error) {
	st, err := tn.lc.Status(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range st.Peer {
		if isMullvad(p.DNSName) {
			continue
		}
		if s := shortName(p.DNSName, tn.suffix); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// liveTailnets returns a copy of the running set.
func (d *Daemon) liveTailnets() []*Tailnet {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]*Tailnet(nil), d.tailnets...)
}

// syncTailnets makes the running set match cfg: added tailnets start,
// removed or disabled ones stop, a cidr/tun change is stop+start, and
// everything else (resources, allow_all, domain) swaps in place. Startup and
// every config mutation funnel through here, so nothing needs a service
// restart. Tailnets left in the config that fail to start are reported as an
// error and retried on the next sync — never dropped from the file.
func (d *Daemon) syncTailnets(cfg *Config) error {
	if d.rt.starter == nil {
		d.rt.starter = startTailnet
	}
	if d.rt.cleanupTUN == nil {
		d.rt.cleanupTUN = cleanupTUNImpl
	}

	wantByName := make(map[string]*TailnetConf, len(cfg.Tailnets))
	for i := range cfg.Tailnets {
		wantByName[strings.ToLower(cfg.Tailnets[i].Name)] = &cfg.Tailnets[i]
	}

	// Stop pass: gone from config, disabled, or structurally changed.
	for _, tn := range d.liveTailnets() {
		tc, want := wantByName[strings.ToLower(tn.conf.Name)]
		if !want || !tc.enabled() || tn.conf.CIDR != tc.CIDR || tn.conf.TUN != tc.TUN || tn.conf.Hostname != tc.Hostname || tn.conf.ReportPosture != tc.ReportPosture {
			d.stopTailnet(tn)
			continue
		}
		// Mutable swap. The registry must follow a domain change here or DNS
		// would keep matching the old friendly suffix (the watcher only
		// re-registers the resolved side).
		if tn.conf.Domain != tc.Domain {
			d.reg.registerDomain(tc.Name, tc.domainName())
		}
		tn.conf = *tc
	}

	// Start pass: enabled entries not yet running (added, restarted after a
	// cidr/tun change, or failed earlier and retried).
	live := make(map[string]bool)
	for _, tn := range d.liveTailnets() {
		live[strings.ToLower(tn.conf.Name)] = true
	}
	var startErrs []string
	for _, tc := range cfg.Tailnets {
		if !tc.enabled() || live[strings.ToLower(tc.Name)] {
			continue
		}
		if err := d.startOne(tc); err != nil {
			startErrs = append(startErrs, fmt.Sprintf("%s: %v", tc.Name, err))
			if isTUNBusy(err) {
				// the kernel can need tens of seconds to release the name
				// (deferred device teardown) — retry patiently in the background
				d.spawnTUNRetry(tc)
			}
			continue
		}
	}
	d.applySelections()
	d.recordApplied()
	if len(startErrs) > 0 {
		return fmt.Errorf("tailnets in config but not started (retried on every config change and `reload`): %s", strings.Join(startErrs, "; "))
	}
	return nil
}

// isTUNBusy reports whether a start error is the kernel holding the tun
// name — the only failure safe to blindly retry (openTUN fails before any
// resource exists).
func isTUNBusy(err error) bool {
	return err != nil && strings.Contains(err.Error(), "device or resource busy")
}

// startOne starts one tailnet (quick busy retries included) and adds it to
// the running set. Shared by syncTailnets and the background busy retry.
func (d *Daemon) startOne(tc TailnetConf) error {
	if err := d.reg.add(tc); err != nil {
		return err
	}
	slog.Info("tailnet starting", "name", tc.Name, "tun", tc.TUN, "cidr", tc.CIDR)
	tn, err := startWithTUNRetry(d.rt.starter, d.rt.ctx, tc, d.reg, d.rt.mtu, d.rt.baseDir, d.applySelections, d.rt.rs)
	if err != nil {
		d.reg.remove(tc.Name)
		return err
	}
	m := d.reg.metricsFor(tc.Name)
	m.starts.Add(1)
	m.startedAt.Store(time.Now().UnixNano())
	m.health.Store(nil) // the watchdog has not probed this instance yet
	d.mu.Lock()
	d.tailnets = append(d.tailnets, tn)
	d.mu.Unlock()
	return nil
}

// tunRetryBackoff is the schedule a parked busy-TUN start retries on after
// the quick in-sync attempts. Swappable in tests for a fast schedule.
var tunRetryBackoff = []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 45 * time.Second}

// spawnTUNRetry retries a busy-TUN start in the background: one goroutine
// per tailnet name (a second spawn while one is pending is a no-op), on
// tunRetryBackoff, until it starts, the tailnet leaves the config, or the
// daemon shuts down.
func (d *Daemon) spawnTUNRetry(tc TailnetConf) {
	d.mu.Lock()
	if d.tunRetries[tc.Name] {
		d.mu.Unlock()
		return
	}
	d.tunRetries[tc.Name] = true
	d.mu.Unlock()
	go func() {
		defer func() {
			d.mu.Lock()
			delete(d.tunRetries, tc.Name)
			d.mu.Unlock()
		}()
		// nil-safe lifetime: a nil rt.ctx (tests, or a daemon built without
		// one) must not panic in the goroutine — a nil channel simply never
		// fires, so the retry still honours config/ctx removal below.
		var lifetime <-chan struct{}
		if d.rt.ctx != nil {
			lifetime = d.rt.ctx.Done()
		}
		for _, wait := range tunRetryBackoff {
			select {
			case <-lifetime:
				return
			case <-time.After(wait):
			}
			// Serialize with disable/reset and reload the current config: the
			// captured conf may contain an old enrollment key or enabled flag.
			if done, err := d.retryTailnet(tc.Name); done {
				return
			} else if err != nil {
				slog.Warn("tailnet background retry failed", "name", tc.Name, "err", err)
			}
		}
		slog.Warn("tun name stayed busy; retried again on the next config change or `reload`", "name", tc.Name, "tun", tc.TUN)
	}()
}

func (d *Daemon) retryTailnet(name string) (done bool, err error) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	cfg, err := loadConfig(d.cfgPath)
	if err != nil {
		return false, err
	}
	tc := confByName(cfg, name)
	d.mu.Lock()
	running := d.tailnetByName(name) != nil
	d.mu.Unlock()
	if tc == nil || !tc.enabled() || running {
		return true, nil
	}
	if err := d.startOne(*tc); err != nil {
		return false, err
	}
	d.applySelections()
	slog.Info("tailnet started after busy retry", "name", tc.Name, "tun", tc.TUN)
	return true, nil
}

// startWithTUNRetry retries a start whose TUN name is briefly held: the
// predecessor process during a systemd restart (or a just-stopped sibling in
// the same sync) can keep the interface for a moment while it unwinds.
// Retrying only the busy error is safe — openTUN fails before any resource
// exists, so a re-attempt has no side effects to clean up.
func startWithTUNRetry(starter func(context.Context, TailnetConf, *registry, uint32, string, func(), *resolvedSync) (*Tailnet, error), ctx context.Context, tc TailnetConf, reg *registry, mtu uint32, baseDir string, onRunning func(), rs *resolvedSync) (*Tailnet, error) {
	for try := 0; ; try++ {
		tn, err := starter(ctx, tc, reg, mtu, baseDir, onRunning, rs)
		if err == nil || try >= 2 || !strings.Contains(err.Error(), "device or resource busy") {
			return tn, err
		}
		slog.Warn("tun name busy, retrying", "name", tc.Name, "tun", tc.TUN, "attempt", try+1)
		time.Sleep(500 * time.Millisecond)
	}
}

// stopTailnet tears one tailnet down: out of the list, resolved reverted
// while its TUN still exists, registry scrubbed, then goroutines + TUN +
// tsnet. Stop alone keeps state for disable/restart; deletion purges it only
// after this teardown has finished.
func (d *Daemon) stopTailnet(tn *Tailnet) {
	d.mu.Lock()
	d.tailnets = slices.DeleteFunc(d.tailnets, func(t *Tailnet) bool { return t == tn })
	d.mu.Unlock()
	if tn.resolved != nil {
		tn.resolved.revert(tn.dev)
	}
	d.reg.remove(tn.conf.Name)
	// Drop the route and address we put on the device before its fd closes:
	// the kernel's deferred teardown can wait on them and keep the name busy
	// (TUNSETIFF EBUSY) for a stop/start of the same tailnet.
	if d.rt.cleanupTUN != nil {
		d.rt.cleanupTUN(tn.conf.CIDR, tn.dev)
	}
	tn.Close()
	slog.Info("tailnet stopped", "name", tn.conf.Name, "tun", tn.dev)
}

// applySelections resolves every running tailnet's configured selections,
// seeds deterministic synthetic IPs, and rewrites the /etc/hosts managed
// block. Called on each tailnet's transition to Running and on reload. A
// per-tailnet watcher firing at the same time just re-runs the same
// idempotent rewrite.
func (d *Daemon) applySelections() {
	d.mu.Lock()
	defer d.mu.Unlock()

	var entries []hostsEntry
	for _, tn := range d.tailnets {
		state, _ := tn.status()
		if state != "Running" {
			tn.setApplied(0)
			continue
		}
		st, err := tn.lc.Status(context.Background())
		if err != nil {
			slog.Warn("selection status failed", "name", tn.conf.Name, "err", err)
			continue
		}
		pins, err := loadPins(tn.stateDir)
		if err != nil {
			slog.Error("selection pins unreadable", "name", tn.conf.Name, "err", err)
			continue
		}
		conf := d.confFor(tn.conf.Name)
		svcs, err := d.serviceList(context.Background(), tn)
		if err != nil {
			slog.Warn("service discovery failed", "name", tn.conf.Name, "err", err)
		}
		resolved, errs, changed := resolveSelections(tn.suffix, conf, st, svcs, pins)
		if tn.newSkips(errs, len(st.Peer)) {
			for _, e := range errs {
				slog.Error("selection skipped", "name", tn.conf.Name, "resource", e)
			}
		}
		if down := offlineSelected(resolved, st); tn.newOfflineSel(down) && len(down) > 0 {
			slog.Warn("selected peers are offline — their names resolve but connections will time out",
				"name", tn.conf.Name, "count", len(down), "peers", strings.Join(down, ","))
		}
		if changed {
			if err := savePins(tn.stateDir, pins); err != nil {
				slog.Error("selection pins unwritable", "name", tn.conf.Name, "err", err)
			}
		}
		// Seed in sorted-FQDN order so synthetic IPs are stable across restarts.
		fqdns := make([]string, 0, len(resolved))
		for _, r := range resolved {
			fqdns = append(fqdns, r.FQDN)
		}
		sort.Strings(fqdns)
		d.reg.seed(conf.Name, fqdns)
		applied := 0
		for _, r := range resolved {
			ip, ok := d.reg.allocate(conf.Name, r.FQDN)
			if !ok {
				slog.Error("synthetic range exhausted", "name", conf.Name, "resource", r.Short)
				continue
			}
			entries = append(entries, hostsEntry{
				IP:          ip.String(),
				Alias:       strings.TrimPrefix(r.Short, "svc:"), // bare name; qualified below if needed
				FQDN:        r.FQDN,
				Tailnet:     conf.Name,
				Native:      conf.NativeDNS,
				Domain:      conf.domainName(),
				ForceDomain: conf.DomainHosts,
			})
			applied++
		}
		tn.setApplied(applied)
	}
	// Bare names by default, qualified only where two tailnets would write
	// the same name (or domain_hosts forces it) — one deterministic spelling
	// per resource, like the rest of /etc/hosts.
	qualifyHostsAliases(entries)
	// Every netmap push lands here; only a real rewrite is worth a log line.
	if changed, err := writeHostsBlock(d.hostsFile, entries); err != nil {
		slog.Error("hosts block rewrite failed", "path", d.hostsFile, "err", err)
	} else if changed {
		d.hostsRewrites.Add(1)
		slog.Info("hosts block updated", "path", d.hostsFile, "entries", len(entries))
	}
}

// offlineSelected returns the short names of selected peers that control
// reports offline (sorted). Services have no single host to be offline, so
// only peer selections (those with a node ID) count. A selection rule like
// host:*-compute-* happily matches dead nodes; this is how that shows up.
func offlineSelected(resolved []selectedResource, st *ipnstate.Status) []string {
	if st == nil {
		return nil
	}
	online := make(map[string]bool, len(st.Peer))
	for _, p := range st.Peer {
		online[string(p.ID)] = p.Online
	}
	var down []string
	for _, r := range resolved {
		if r.Target != "" && !online[r.Target] {
			down = append(down, r.Short)
		}
	}
	sort.Strings(down)
	return down
}

// confFor returns the current on-disk config for a tailnet, falling back to
// the daemon-start snapshot if the file is unreadable. loadConfig (not raw
// Unmarshal) so commented configs parse.
func (d *Daemon) confFor(name string) TailnetConf {
	if c, err := loadConfig(d.cfgPath); err == nil {
		if tc := confByName(c, name); tc != nil {
			return *tc
		}
	}
	for _, tn := range d.tailnets {
		if tn.conf.Name == name {
			return tn.conf
		}
	}
	return TailnetConf{Name: name}
}

// tailnetInConfig reports whether name exists in the config file. Such a
// tailnet may still not be running (parked start) — distinct from unknown.
func (d *Daemon) tailnetInConfig(name string) bool {
	c, err := loadConfig(d.cfgPath)
	return err == nil && confByName(c, name) != nil
}

// confByName finds a tailnet's conf by name.
func confByName(c *Config, name string) *TailnetConf {
	for i := range c.Tailnets {
		if strings.EqualFold(c.Tailnets[i].Name, name) {
			return &c.Tailnets[i]
		}
	}
	return nil
}

// cloneConfig deep-copies c through a JSON round trip — enough to diff
// against the patched result.
func cloneConfig(c *Config) (*Config, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	var out Config
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// applyConfigUpdate is the one path by which the daemon edits its config: fn
// mutates a parsed copy, the file is rewritten comment-preserving (hujson
// AST), and syncTailnets makes the running set match (starts/stops included).
// Returns a notice naming global fields fn changed that only a service
// restart can apply. Manual edits keep working — the file is re-read on every
// update and `reload` syncs them live.
func (d *Daemon) applyConfigUpdate(fn func(*Config) error) (string, error) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	cfg, err := loadConfig(d.cfgPath)
	if err != nil {
		return "", err
	}
	prev, err := cloneConfig(cfg)
	if err != nil {
		return "", err
	}
	if err := fn(cfg); err != nil {
		return "", err
	}
	if err := patchConfigFile(d.cfgPath, prev, cfg); err != nil {
		return "", err
	}
	notice := restartNotice(prev, cfg)
	if serr := d.syncTailnets(cfg); serr != nil {
		// the requested change IS written; a start failure just parks the
		// tailnet (retried on the next change, `reload`, or the background
		// busy retry) — report it as a notice, not a request failure
		notice = strings.TrimSpace(notice + "; " + serr.Error())
	}
	return notice, nil
}

// restartNotice names the global (non-tailnet) fields that changed and need
// a service restart — everything tailnet-level applies live via syncTailnets.
func restartNotice(prev, next *Config) string {
	var fields []string
	if prev.MTU != next.MTU {
		fields = append(fields, "mtu")
	}
	if prev.DNSListen != next.DNSListen {
		fields = append(fields, "dns_listen")
	}
	if prev.UpstreamDNS != next.UpstreamDNS {
		fields = append(fields, "upstream_dns")
	}
	if prev.StateDir != next.StateDir {
		fields = append(fields, "state_dir")
	}
	if prev.HostsFile != next.HostsFile {
		fields = append(fields, "hosts_file")
	}
	if prev.UIListen != next.UIListen {
		fields = append(fields, "ui_listen")
	}
	if len(fields) == 0 {
		return ""
	}
	return "restart needed for: " + strings.Join(fields, ", ")
}

// reload re-reads the config file and syncs the running tailnets to it, so
// manual edits (tailnets included) apply without a service restart. Only
// globals (mtu, dns_listen, upstream_dns, state_dir, hosts_file, ui_listen)
// still need one.
func (d *Daemon) reload() string {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	cfg, err := loadConfig(d.cfgPath)
	if err != nil {
		return "config unreadable: " + err.Error()
	}
	if err := d.syncTailnets(cfg); err != nil {
		return err.Error()
	}
	return "config re-read and applied (tailnets started/stopped as needed); globals (mtu, dns_listen, upstream_dns, state_dir, hosts_file, ui_listen) still need a restart"
}

// --- JSON wire types (shared with the client) ---

type peerJSON struct {
	Name     string   `json:"name"`
	FQDN     string   `json:"fqdn,omitempty"` // full MagicDNS name (peers --details)
	IP       string   `json:"ip"`
	OS       string   `json:"os"`
	Online   bool     `json:"online"`
	Services []int    `json:"services"`
	Selected bool     `json:"selected"`       // effective: resources, locked, allow_all, or an auto rule
	Tags     []string `json:"tags,omitempty"` // ACL tags — the UI turns each into a one-click tag: rule
}

type tailnetPeersJSON struct {
	Name   string     `json:"name"`
	Suffix string     `json:"suffix"`
	Up     int        `json:"up"`
	Peers  []peerJSON `json:"peers"`
}

type tailnetStatusJSON struct {
	Name       string `json:"name"`
	Suffix     string `json:"suffix"`
	CIDR       string `json:"cidr"`
	Hostname   string `json:"hostname"` // node name reported inside the tailnet
	AssignedIP string `json:"assigned_ip"`
	State      string `json:"state"` // NeedsLogin, Running, …
	LoginURL   string `json:"login_url,omitempty"`
	Selected   int    `json:"selected"` // selections currently in the hosts block
	Peers      int    `json:"peers"`
	Up         int    `json:"up"`

	// DNSRegistered is true when this tailnet's systemd-resolved routing
	// domains are applied (host DNS reaches our responder). Always false in
	// containers: resolv.conf is ours there.
	DNSRegistered bool `json:"dns_registered"`
}

type checkJSON struct {
	Host       string `json:"host"`
	Tailnet    string `json:"tailnet"`
	Suffix     string `json:"suffix"`
	ResolvedIP string `json:"resolved_ip"`
	Result     string `json:"result"` // open | unreachable | resolve_failed | no_tailnet
	Detail     string `json:"detail"`
	LatencyMS  int64  `json:"latency_ms"`
	Banner     string `json:"banner"`
}

func (d *Daemon) tailnetNames() []string {
	out := make([]string, 0, len(d.tailnets))
	for _, tn := range d.tailnets {
		out = append(out, tn.conf.Name)
	}
	return out
}

// controlMux builds the control API routes — shared by the unix socket and
// any other listener (web UI).
func (d *Daemon) controlMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", d.handleStatus)
	mux.HandleFunc("GET /peers", d.handlePeers)
	mux.HandleFunc("GET /services", d.handleServices)
	mux.HandleFunc("GET /applied", d.handleApplied)
	mux.HandleFunc("GET /metrics", d.handleMetrics)
	mux.HandleFunc("GET /metrics/history", d.handleMetricsHistory)
	mux.HandleFunc("GET /check", d.handleCheck)
	mux.HandleFunc("GET /config", d.handleConfig)
	mux.HandleFunc("POST /config", d.handleUpdateConfig)
	mux.HandleFunc("POST /login", d.handleLogin)
	mux.HandleFunc("POST /reload", d.handleReload)
	mux.HandleFunc("POST /tailnet/{name}/select", d.handleSelect)
	mux.HandleFunc("POST /tailnet/{name}/select-all", d.handleSelectAll)
	mux.HandleFunc("POST /tailnet/{name}/lock", d.handleLock)
	mux.HandleFunc("POST /tailnet/{name}/forget", d.handleForget)
	mux.HandleFunc("POST /tailnet/{name}/allow-all", d.handleAllowAll)
	mux.HandleFunc("POST /tailnet/{name}/auto", d.handleAuto)
	mux.HandleFunc("POST /tailnet/{name}/native-dns", d.handleNativeDNS)
	mux.HandleFunc("POST /tailnet/{name}/domain-hosts", d.handleDomainHosts)
	mux.HandleFunc("POST /tailnet/{name}/authkey", d.handleAuthKey)
	mux.HandleFunc("POST /tailnet/{name}/enabled", d.handleEnabled)
	mux.HandleFunc("POST /tailnet/{name}/report-posture", d.handleReportPosture)
	mux.HandleFunc("GET /tailnet/{name}/posture-preview", d.handlePosturePreview)
	mux.HandleFunc("POST /tailnet/{name}/clear", d.handleClear)
	mux.HandleFunc("POST /tailnet/{name}/restart", d.handleRestart)
	mux.HandleFunc("POST /tailnet/{name}/reset-identity", d.handleResetIdentity)
	mux.HandleFunc("POST /tailnet/{name}/domain", d.handleDomain)
	mux.HandleFunc("POST /tailnet/{name}/hostname", d.handleHostname)
	mux.HandleFunc("POST /tailnet/{name}/cidr", d.handleCIDR)
	mux.HandleFunc("POST /tailnet/{name}/tun", d.handleTUN)
	mux.HandleFunc("POST /tailnet", d.handleAddTailnet)
	mux.HandleFunc("DELETE /tailnet/{name}", d.handleRemoveTailnet)
	return mux
}

// serveControl runs the unix-socket control API until ctx is cancelled.
func (d *Daemon) serveControl(ctx context.Context, sockPath string) {
	if err := os.MkdirAll(filepath.Dir(sockPath), 0755); err != nil {
		slog.Error("control mkdir", "err", err)
		return
	}
	os.Remove(sockPath) // unlink stale socket
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		slog.Error("control listen", "path", sockPath, "err", err)
		return
	}
	os.Chmod(sockPath, 0660)

	srv := &http.Server{Handler: d.controlMux()}
	go func() { <-ctx.Done(); srv.Close(); os.Remove(sockPath) }()

	slog.Info("control socket up", "path", sockPath)
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		slog.Error("control serve", "err", err)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (d *Daemon) handleStatus(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]tailnetStatusJSON, 0, len(d.tailnets))
	for _, tn := range d.tailnets {
		state, loginURL := tn.status()
		ts := tailnetStatusJSON{Name: tn.conf.Name, Suffix: tn.suffix, CIDR: tn.conf.CIDR, Hostname: tn.conf.nodeHostname(), AssignedIP: tn.assignedIP, State: state, LoginURL: loginURL, Selected: tn.selectedCount()}
		ts.DNSRegistered = tn.resolved.isRegistered(tn.dev)
		// lc is nil only in tests: stubbed tailnets have no tsnet client.
		if tn.lc != nil {
			if st, err := tn.lc.Status(r.Context()); err == nil {
				for _, p := range st.Peer {
					if isMullvad(p.DNSName) {
						continue // shared transit, not resources — same filter as `peers`
					}
					ts.Peers++
					if p.Online {
						ts.Up++
					}
				}
			}
		}
		out = append(out, ts)
	}
	// Config-only tailnets (parked after a failed start, or explicitly
	// disabled) must stay visible: "off" has to be distinguishable from
	// "gone", and the UI needs an entry to re-enable from.
	live := make(map[string]bool, len(out))
	for _, ts := range out {
		live[strings.ToLower(ts.Name)] = true
	}
	if cfg, err := loadConfig(d.cfgPath); err == nil {
		for i := range cfg.Tailnets {
			tc := &cfg.Tailnets[i]
			if live[strings.ToLower(tc.Name)] {
				continue
			}
			state := "parked"
			if !tc.enabled() {
				state = "disabled"
			}
			out = append(out, tailnetStatusJSON{Name: tc.Name, CIDR: tc.CIDR, Hostname: tc.nodeHostname(), State: state})
		}
	}
	writeJSON(w, out)
}

func (d *Daemon) handlePeers(w http.ResponseWriter, r *http.Request) {
	filter := strings.ToLower(r.URL.Query().Get("filter"))
	ports := parsePorts(r.URL.Query().Get("ports"))
	// Snapshot the running set under the lock — sync/stop mutate it concurrently
	// (a stop mid-poll used to race this loop). The Tailnet pointers stay valid;
	// status calls on a stopped one just return errors and are handled below.
	d.mu.Lock()
	tailnets := append([]*Tailnet(nil), d.tailnets...)
	d.mu.Unlock()
	out := make([]tailnetPeersJSON, 0, len(tailnets))

	for _, tn := range tailnets {
		tp := tailnetPeersJSON{Name: tn.conf.Name, Suffix: tn.suffix}
		st, err := tn.lc.Status(r.Context())
		if err != nil {
			out = append(out, tp)
			continue
		}
		var matched []*ipnstate.PeerStatus
		for _, p := range st.Peer {
			if isMullvad(p.DNSName) {
				continue // shared transit infrastructure, not a resource
			}
			short := shortName(p.DNSName, tn.suffix)
			if filter != "" && !strings.Contains(short, filter) {
				continue
			}
			matched = append(matched, p)
			if p.Online {
				tp.Up++
			}
		}
		sort.Slice(matched, func(i, j int) bool { return matched[i].DNSName < matched[j].DNSName })

		services := probePeers(r.Context(), tn.ts.Dial, matched, ports)
		// effective selection = resources ∪ locked ∪ allow_all ∪ auto rules —
		// the same union resolveSelections applies, so the checkbox state and
		// the hosts block can't disagree
		conf := d.confFor(tn.conf.Name)
		for _, p := range matched {
			ip := ""
			if len(p.TailscaleIPs) > 0 {
				ip = p.TailscaleIPs[0].String()
			}
			var tags []string
			if p.Tags != nil {
				tags = p.Tags.AsSlice()
			}
			short := shortName(p.DNSName, tn.suffix)
			tp.Peers = append(tp.Peers, peerJSON{
				Name: short, FQDN: strings.TrimSuffix(p.DNSName, "."), IP: ip, OS: p.OS, Online: p.Online, Services: services[ip], Tags: tags,
				Selected: conf.AllowAll || slices.Contains(conf.Resources, short) || slices.Contains(conf.Locked, short) || autoPeerRule(conf.AutoSelect, short, tags) != "",
			})
		}
		out = append(out, tp)
	}
	writeJSON(w, out)
}

// handleServices lists the advertised VIP services visible to each tailnet,
// alongside whether the config already selects them. Advertised Ports are
// shown as metadata — services are never port-probed.
func (d *Daemon) handleServices(w http.ResponseWriter, r *http.Request) {
	// Snapshot the running set under the lock, same as handlePeers.
	d.mu.Lock()
	tailnets := append([]*Tailnet(nil), d.tailnets...)
	d.mu.Unlock()
	out := make([]tailnetServicesJSON, 0, len(tailnets))
	for _, tn := range tailnets {
		ts := tailnetServicesJSON{Name: tn.conf.Name, Suffix: tn.suffix}
		svcs, err := d.serviceList(r.Context(), tn)
		if err != nil {
			// The tailnet is visible even if its service list is not (not
			// Running yet, or discovery unavailable): report it empty rather
			// than failing the whole request.
			out = append(out, ts)
			continue
		}
		conf := d.confFor(tn.conf.Name)
		hostTags := d.svcTagsFor(r.Context(), tn, svcs)
		for _, name := range serviceNames(svcs) {
			sd := svcs[tailcfg.ServiceName(name)]
			vips := make([]string, 0, len(sd.Addrs))
			for _, a := range sd.Addrs {
				vips = append(vips, a.String())
			}
			ports := make([]string, 0, len(sd.Ports))
			for _, p := range sd.Ports {
				ports = append(ports, p.String())
			}
			ts.Services = append(ts.Services, serviceJSON{
				Name:        name,
				DisplayName: orDefault(sd.DisplayName, name),
				VIPs:        vips,
				Ports:       ports,
				Selected:    slices.Contains(conf.Resources, name) || slices.Contains(conf.Locked, name) || autoSvcRule(conf.AutoSelect, name, sd, hostTags[tailcfg.ServiceName(name)]) != "",
			})
		}
		out = append(out, ts)
	}
	writeJSON(w, out)
}

// recordApplied snapshots the config file's mtime after a successful sync, so
// a later manual edit is visible as drift until the next reload.
func (d *Daemon) recordApplied() {
	fi, err := os.Stat(d.cfgPath)
	if err != nil {
		return
	}
	d.appliedMu.Lock()
	d.appliedAt = time.Now()
	d.appliedMtime = fi.ModTime()
	d.appliedMu.Unlock()
}

// appliedJSON is the /applied reply: whether the on-disk config differs from
// what the daemon last applied, and when that apply happened.
type appliedJSON struct {
	Dirty     bool   `json:"dirty"`
	AppliedAt string `json:"applied_at,omitempty"` // RFC3339
}

// handleApplied reports config drift: true when the file's mtime is newer than
// the last apply (a manual edit, or a change that failed to write back).
func (d *Daemon) handleApplied(w http.ResponseWriter, r *http.Request) {
	fi, err := os.Stat(d.cfgPath)
	d.appliedMu.Lock()
	at, mt := d.appliedAt, d.appliedMtime
	d.appliedMu.Unlock()
	out := appliedJSON{}
	if !mt.IsZero() {
		out.Dirty = err == nil && fi.ModTime().After(mt)
	}
	if !at.IsZero() {
		out.AppliedAt = at.Format(time.RFC3339)
	}
	writeJSON(w, out)
}

// handleRestart stops and restarts one tailnet in place — the manual recovery
// for a node a network outage left dark. Node state (and login) is kept.
func (d *Daemon) handleRestart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if d.tailnetByName(name) == nil {
		if d.tailnetInConfig(name) {
			writeErr(w, http.StatusConflict, "tailnet is in the config but not running — `reload` retries it")
			return
		}
		writeErr(w, http.StatusNotFound, "no such tailnet (known: "+strings.Join(d.tailnetNames(), ", ")+")")
		return
	}
	if err := d.restartTailnet(name); err != nil {
		writeErr(w, http.StatusInternalServerError, "restart failed: "+err.Error())
		return
	}
	writeJSON(w, map[string]string{"ok": "tailnet restarted (node state kept — no re-login)"})
}

// healthWatch is the daemon's self-heal loop. tsnet normally reconnects on its
// own after an outage, but a node can get stuck or its datapath can die; this
// restarts such a tailnet in place so the host does not stay dark until a
// manual restart. Resume and network switches additionally trigger an
// immediate forced pass — see watchNetworkEvents.
func (d *Daemon) healthWatch(ctx context.Context) {
	events := watchNetworkEvents(ctx)
	tick := time.NewTicker(healthTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			d.checkHealth(ctx, false)
		case <-events:
			// Let the link settle first (wifi reassociation, dhcp) — a forced
			// pass while still offline would restart nodes into the void. If
			// it is still down after the settle, drop the event: the route
			// returning fires a fresh one.
			select {
			case <-ctx.Done():
				return
			case <-time.After(resumeSettle):
			}
			if !hasDefaultRoute() {
				continue
			}
			slog.Info("network change detected — probing tailnet health (fast recovery)")
			d.checkHealth(ctx, true)
		}
	}
}

// checkHealth probes every tailnet and restarts the unhealthy ones in place.
// force marks the event-driven pass after a resume or network switch settled:
// the unhealthyAfter grace is skipped and probes get the longer timeout, since
// disco paths are cold right after a link change and a 3s pong window can
// misread a healthy-but-slow node as dark.
func (d *Daemon) checkHealth(ctx context.Context, force bool) {
	probeWait := healthProbeTimeout
	if force {
		probeWait = forceProbeWait
	}
	for _, tn := range d.liveTailnets() {
		if tn.lc == nil {
			continue // test stub
		}
		online, reason := d.tailnetOnline(ctx, tn, probeWait)
		now := time.Now()
		h := d.health[tn.conf.Name]
		if h == nil {
			h = &tailnetHealth{}
			d.health[tn.conf.Name] = h
		}
		noteHealthTransition(tn.conf.Name, h, online, reason, now)
		if online {
			h.lastOnline = now
			h.everOnline = true
		}
		m := d.reg.metricsFor(tn.conf.Name)
		hj := &healthJSON{Online: online, CheckedAt: now, Reason: reason}
		if !online {
			hj.OfflineSince = h.offlineSince
		}
		m.health.Store(hj) // published for /metrics; h itself stays watchdog-private
		dead := tn.forwarderDead()
		if !needsRestart(h, dead, now, force) {
			continue
		}
		m.watchdogRestarts.Add(1)
		slog.Warn("tailnet unhealthy — restarting in place (node state kept, no re-login)",
			"name", tn.conf.Name, "online", online, "forwarder_dead", dead, "after_network_change", force,
			"last_online", h.lastOnline.Format(time.RFC3339))
		h.lastRestart = now
		h.lastOnline = now // grace window for the restart to come up
		if err := d.restartTailnet(tn.conf.Name); err != nil {
			slog.Error("health restart failed", "name", tn.conf.Name, "err", err)
		}
	}
}

// tailnetOnline is the full online signal for one tailnet: backend Running
// with the control-plane Self.Online, plus a datapath pong through the path
// the forwarder actually uses. An open map poll with dead peer paths is
// exactly the stuck state this watchdog exists to catch, so either half
// failing reads as offline.
// The reason names which half failed (and carries tsnet's own health
// warnings) so a later watchdog restart is explainable from the log.
func (d *Daemon) tailnetOnline(ctx context.Context, tn *Tailnet, probeWait time.Duration) (online bool, reason string) {
	st, err := tn.lc.Status(ctx)
	switch {
	case err != nil:
		return false, "status unavailable: " + err.Error()
	case st.BackendState != "Running":
		return false, withHealth("backend state "+st.BackendState, st.Health)
	case st.Self == nil:
		return false, withHealth("no self node in status", st.Health)
	case !st.Self.Online:
		return false, withHealth("control reports this node offline", st.Health)
	}
	if ok, tried := d.datapathOK(ctx, tn, st, probeWait); !ok {
		return false, withHealth(fmt.Sprintf("datapath probe failed — %d online peer(s) did not answer a ping", tried), st.Health)
	}
	return true, ""
}

// withHealth appends tsnet's health warnings (DERP, control reachability,
// clock skew …) to an offline reason — the closest thing to a root cause the
// node itself reports.
func withHealth(reason string, health []string) string {
	if len(health) == 0 {
		return reason
	}
	return reason + "; health: " + strings.Join(health, " | ")
}

// noteHealthTransition logs a tailnet going offline (and why) and coming back,
// once per change rather than on every 30s tick. Caller is checkHealth.
func noteHealthTransition(name string, h *tailnetHealth, online bool, reason string, now time.Time) {
	if online {
		if h.offlineReason != "" {
			slog.Info("tailnet healthy again", "name", name, "offline_for", now.Sub(h.offlineSince).Round(time.Second).String())
		}
		h.offlineReason = ""
		return
	}
	if h.offlineReason == "" {
		h.offlineSince = now
	}
	if reason != h.offlineReason {
		slog.Warn("tailnet reads offline", "name", name, "reason", reason)
	}
	h.offlineReason = reason
}

// datapathOK probes peer traffic with the same TSMP ping `check` uses.
// Only peers control reports online are fair targets — an offline peer must
// never read as our datapath being dead. A few random tries weed out peers
// with broken disco (a fixed pair would let two bad peers fail every tick);
// no probeable peer is vacuously true (nothing to prove it wrong, so health
// falls back to the control-plane signal). probeWait bounds each ping (3s on
// the regular tick; 10s on the after-resume pass, when disco is cold and
// pongs relay through DERP). tried is how many peers were pinged.
func (d *Daemon) datapathOK(ctx context.Context, tn *Tailnet, st *ipnstate.Status, probeWait time.Duration) (ok bool, tried int) {
	peers := make([]*ipnstate.PeerStatus, 0, len(st.Peer))
	for _, p := range st.Peer {
		peers = append(peers, p)
	}
	targets := probeTargets(peers)
	if len(targets) == 0 {
		return true, 0
	}
	ping := newPinger(tn.lc)
	for _, ip := range targets {
		pctx, cancel := context.WithTimeout(ctx, probeWait)
		_, ok := ping(pctx, ip)
		cancel()
		if ok {
			return true, len(targets)
		}
	}
	return false, len(targets)
}

// watchNetworkEvents detects the two host events the 30s health tick is too
// slow for: a suspend/resume (the kernel uptime in /proc/uptime keeps
// counting through suspend while the monotonic clock does not — a jump
// between polls means the system slept) and a default-route change (network
// switch, wifi ↔ ethernet). One buffered, coalesced send; best-effort —
// unreadable /proc just means no fast recovery, the regular tick still runs.
//
// ponytail: /proc polling, not rtnetlink or logind signals — an intra-network
// roam that keeps the same gateway stays invisible here and waits for the
// 90s watchdog; move to netlink/logind if that gap ever matters.
func watchNetworkEvents(ctx context.Context) <-chan struct{} {
	out := make(chan struct{}, 1)
	go func() {
		tick := time.NewTicker(netWatchTick)
		defer tick.Stop()
		var lastUptime time.Duration
		var lastRoutes string
		var lastAt time.Time
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			up, err := readUptime()
			if err != nil {
				continue
			}
			routes := defaultRoutes()
			if !lastAt.IsZero() {
				if suspendedSince(up-lastUptime, time.Since(lastAt)) > suspendJitter || routes != lastRoutes {
					select {
					case out <- struct{}{}:
					default:
					}
				}
			}
			lastUptime, lastRoutes, lastAt = up, routes, time.Now()
		}
	}()
	return out
}

// suspendedSince reports how much longer the kernel uptime advanced than the
// monotonic clock did between two polls — the time the system spent
// suspended. Scheduling jitter can make uptime read a hair behind the clock;
// that clamps to zero rather than going negative.
func suspendedSince(uptimeAdvanced, monotonicElapsed time.Duration) time.Duration {
	if d := uptimeAdvanced - monotonicElapsed; d > 0 {
		return d
	}
	return 0
}

// readUptime returns the kernel uptime (CLOCK_BOOTTIME — includes suspend)
// from /proc/uptime.
func readUptime() (time.Duration, error) {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	return parseUptime(string(b))
}

// parseUptime is readUptime on bytes (testable without /proc).
func parseUptime(s string) (time.Duration, error) {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0, fmt.Errorf("uptime: empty")
	}
	sec, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, fmt.Errorf("uptime %q: %w", f[0], err)
	}
	return time.Duration(sec * float64(time.Second)), nil
}

// defaultRoutes renders the default routes (iface + gateway) as one
// comparable string — change detection only, so the gateway stays raw hex.
// Empty string means no default route (offline).
func defaultRoutes() string {
	b, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	return parseDefaultRoutes(string(b))
}

// parseDefaultRoutes is defaultRoutes on bytes (testable without /proc).
// Rows are sorted so a reorder is not a change.
func parseDefaultRoutes(procRoute string) string {
	var rows []string
	for _, line := range strings.Split(procRoute, "\n")[1:] { // header first
		f := strings.Fields(line)
		if len(f) < 3 || f[1] != "00000000" {
			continue // not a default route
		}
		rows = append(rows, f[0]+" "+f[2])
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

// hasDefaultRoute reports whether the host currently has anywhere to send
// packets — the precondition for a forced health pass (restarting nodes
// while offline just parks them in a void until the link returns).
func hasDefaultRoute() bool {
	return defaultRoutes() != ""
}

// probeTargets picks up to probeTries online peers at random as TSMP targets.
// Random, not fixed: on a large tailnet a fixed pair (say the lowest IPs) can
// both be peers that never answer, failing every tick while the datapath is
// fine — a fresh sample each tick cannot get stuck on them.
func probeTargets(peers []*ipnstate.PeerStatus) []netip.Addr {
	var ips []netip.Addr
	for _, p := range peers {
		if p == nil || !p.Online || len(p.TailscaleIPs) == 0 {
			continue
		}
		ips = append(ips, p.TailscaleIPs[0])
	}
	rand.Shuffle(len(ips), func(i, j int) { ips[i], ips[j] = ips[j], ips[i] })
	if len(ips) > probeTries {
		ips = ips[:probeTries]
	}
	return ips
}

// restartTailnet stops and starts one tailnet in place, keeping its state dir
// (and login). Serialized with config mutations through cfgMu.
func (d *Daemon) restartTailnet(name string) error {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	d.mu.Lock()
	tn := d.tailnetByName(name)
	d.mu.Unlock()
	if tn == nil {
		return fmt.Errorf("tailnet %q is not running (use `reload` for a parked one)", name)
	}
	tc := tn.conf
	slog.Info("restarting tailnet", "name", tc.Name, "tun", tc.TUN)
	d.stopTailnet(tn)
	if err := d.startOne(tc); err != nil {
		return err
	}
	d.applySelections()
	return nil
}

// handleClear unselects everything on a tailnet — except locked essentials,
// which survive the clear (they are the always-on infra) and stay selected.
// allow_all goes off too, in one comment-preserving write.
func (d *Daemon) handleClear(w http.ResponseWriter, r *http.Request) {
	// fn runs before note, so the closure can carry what was kept.
	var kept []string
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		kept = append(kept[:0], tc.Locked...)
		tc.Resources = kept
		tc.AllowAll = false
		tc.AutoSelect = nil // a rule left behind would re-select everything on the next apply
		return nil
	}, func(req selectionReq) string {
		if len(kept) == 0 {
			return ""
		}
		return fmt.Sprintf("kept %d locked (%s)", len(kept), strings.Join(kept, ", "))
	})
}

func (d *Daemon) handleCheck(w http.ResponseWriter, r *http.Request) {
	host := strings.TrimSuffix(strings.ToLower(r.URL.Query().Get("host")), ".")
	port, _ := strconv.Atoi(r.URL.Query().Get("port"))
	if port == 0 {
		port = 80
	}
	res := checkJSON{Host: host}

	// locate handles fqdn, friendly alias (host.skynet), and bare names
	// (tried against each tailnet) — same resolution `ping` gets via search.
	tailnet, realFQDN, ok := d.reg.locate(r.Context(), host)
	if !ok {
		res.Result = "resolve_failed"
		writeJSON(w, res)
		return
	}
	tn := d.tailnetByName(tailnet)
	if tn == nil {
		res.Result = "no_tailnet"
		writeJSON(w, res)
		return
	}
	res.Tailnet, res.Suffix = tn.conf.Name, tn.suffix
	ip, ok := tn.resolve(r.Context(), realFQDN)
	if !ok {
		res.Result = "resolve_failed"
		writeJSON(w, res)
		return
	}
	res.ResolvedIP = ip
	target := net.JoinHostPort(ip, strconv.Itoa(port))
	start := time.Now()
	dctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	conn, err := tn.ts.Dial(dctx, "tcp", target)
	res.LatencyMS = time.Since(start).Milliseconds()
	cancel()
	if err != nil {
		res.Result, res.Detail = "unreachable", err.Error()
		writeJSON(w, res)
		return
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	b := make([]byte, 96)
	n, _ := conn.Read(b)
	conn.Close()
	res.Result = "open"
	if n > 0 {
		res.Banner = printable(b[:n])
	}
	writeJSON(w, res)
}

func (d *Daemon) tailnetByName(name string) *Tailnet {
	for _, tn := range d.tailnets {
		if strings.EqualFold(tn.conf.Name, name) {
			return tn
		}
	}
	return nil
}

// loginResult is the /login response: either a login URL to open in a
// browser, or the current state when no action is needed.
type loginResult struct {
	Tailnet  string `json:"tailnet"`
	State    string `json:"state"`
	LoginURL string `json:"login_url,omitempty"`
	Error    string `json:"error,omitempty"`
}

// handleLogin starts (or reports on) browser login for one tailnet. Persistent
// state means this is a one-time action per tailnet; later daemon starts come
// up Running on their own.
func (d *Daemon) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tailnet string `json:"tailnet"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Tailnet == "" {
		writeJSON(w, loginResult{Error: "tailnet is required"})
		return
	}
	d.mu.Lock()
	tn := d.tailnetByName(req.Tailnet)
	known := d.tailnetNames()
	d.mu.Unlock()
	if tn == nil {
		msg := "no such tailnet (known: " + strings.Join(known, ", ") + ")"
		if d.tailnetInConfig(req.Tailnet) {
			msg = "tailnet is in the config but not running — `ts-multinet reload` retries it"
		}
		writeJSON(w, loginResult{Tailnet: req.Tailnet, Error: msg})
		return
	}
	state, pendingURL := tn.status()
	if state == "Running" {
		writeJSON(w, loginResult{Tailnet: req.Tailnet, State: state})
		return
	}
	// A login is already pending: re-triggering would invalidate that URL
	// (and any browser tab mid-auth on it). The backend drops AuthURL from
	// status once the session expires, so an empty URL still gets a fresh one.
	if pendingURL != "" {
		writeJSON(w, loginResult{Tailnet: req.Tailnet, State: state, LoginURL: pendingURL})
		return
	}
	if err := tn.lc.StartLoginInteractive(r.Context()); err != nil {
		writeJSON(w, loginResult{Tailnet: req.Tailnet, State: state, Error: err.Error()})
		return
	}
	// Poll for the auth URL to surface (usually immediate). Fresh nodes can
	// take longer than one request should hold open, so the window is modest
	// and the watcher keeps recording the URL for status/UI to pick up.
	loginURL := ""
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		st, err := tn.lc.Status(r.Context())
		if err == nil && st.AuthURL != "" {
			loginURL = st.AuthURL
			break
		}
		if r.Context().Err() != nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	state, recorded := tn.status() // the watcher may have caught it after the poll gave up
	res := loginResult{Tailnet: req.Tailnet, State: state}
	switch {
	case loginURL != "":
		res.LoginURL = loginURL
	case recorded != "":
		res.LoginURL = recorded
	default:
		res.Error = "login started; the URL will appear in `status` and on the dashboard shortly"
	}
	writeJSON(w, res)
}

// handleReload re-reads the config file and syncs the running tailnets to
// it — manual edits (tailnets included) apply without a service restart.
func (d *Daemon) handleReload(w http.ResponseWriter, r *http.Request) {
	msg := d.reload()
	writeJSON(w, map[string]string{"ok": msg})
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	writeJSON(w, map[string]string{"error": msg})
}

// handleConfig returns the effective on-disk config — the file is the source
// of truth and is re-read on every query.
// authKeyRedacted replaces a stored auth key in every config copy the daemon
// serves; the real value only ever lives in the 0600 config file.
const authKeyRedacted = "(redacted)"

// handleConfig returns the effective on-disk config — the file is the source
// of truth. Auth keys are redacted: this is display-only, and since every
// mutation loads the real file, an update can never wipe a stored key (rotate
// by sending a new one via /authkey or `login <name> <authkey>`).
func (d *Daemon) handleConfig(w http.ResponseWriter, r *http.Request) {
	cfg, err := loadConfig(d.cfgPath)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	for i := range cfg.Tailnets {
		if cfg.Tailnets[i].AuthKey != "" {
			cfg.Tailnets[i].AuthKey = authKeyRedacted
		}
	}
	writeJSON(w, cfg)
}

// minMTU/maxMTU bound the local hop only: mtu sizes the tsmN TUN and our
// gVisor stack, where TCP is terminated, so it is independent of tsnet's own
// WireGuard MTU. 1280 is the IPv6 minimum; 65535 is the TUN/IPv4 maximum.
// Larger means fewer, bigger packets across the TUN.
const (
	minMTU = 1280
	maxMTU = 65535
)

// globalsReq is the POST /config body: the daemon-wide settings only. Every
// field is optional and pointer-typed so "absent" (untouched) is distinct
// from "present but empty" (clear the override, fall back to the default).
// state_dir is accepted only so it can be rejected loudly.
type globalsReq struct {
	MTU         *int    `json:"mtu"`
	DNSListen   *string `json:"dns_listen"`
	UpstreamDNS *string `json:"upstream_dns"`
	UIListen    *string `json:"ui_listen"`
	HostsFile   *string `json:"hosts_file"`
	StateDir    *string `json:"state_dir"`
}

// handleUpdateConfig sets the daemon-wide globals. The config file stays the
// source of truth (patched comment-preserving); these fields only take effect
// at the next service restart, so the reply names the ones that changed in
// needs_restart for the UI to badge.
func (d *Daemon) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var req globalsReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.StateDir != nil {
		writeErr(w, http.StatusBadRequest, "state_dir is manual-only — moving it orphans node state; edit the config file directly and restart")
		return
	}
	if req.MTU != nil && *req.MTU != 0 && (*req.MTU < minMTU || *req.MTU > maxMTU) {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("mtu must be %d..%d (0 resets to the default)", minMTU, maxMTU))
		return
	}
	if req.DNSListen != nil && *req.DNSListen != "" && !validListenAddr(*req.DNSListen) {
		writeErr(w, http.StatusBadRequest, "dns_listen must be host:port")
		return
	}
	if req.UIListen != nil && *req.UIListen != "" && !validListenAddr(*req.UIListen) {
		writeErr(w, http.StatusBadRequest, "ui_listen must be host:port")
		return
	}
	if req.UpstreamDNS != nil && *req.UpstreamDNS != "" && !validUpstreamDNS(*req.UpstreamDNS) {
		writeErr(w, http.StatusBadRequest, "upstream_dns must be an IP or host:port")
		return
	}
	if req.HostsFile != nil && *req.HostsFile != "" && !filepath.IsAbs(*req.HostsFile) {
		writeErr(w, http.StatusBadRequest, "hosts_file must be an absolute path")
		return
	}

	// changed is the request-order list of globals that actually moved (the
	// config-file diff uses the same six fields for its restart notice).
	var changed []string
	notice, err := d.applyConfigUpdate(func(c *Config) error {
		if setInt(&c.MTU, req.MTU) {
			changed = append(changed, "mtu")
		}
		if setStr(&c.DNSListen, req.DNSListen) {
			changed = append(changed, "dns_listen")
		}
		if setStr(&c.UpstreamDNS, req.UpstreamDNS) {
			changed = append(changed, "upstream_dns")
		}
		if setStr(&c.UIListen, req.UIListen) {
			changed = append(changed, "ui_listen")
		}
		if setStr(&c.HostsFile, req.HostsFile) {
			changed = append(changed, "hosts_file")
		}
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ok := "config updated"
	if notice != "" {
		ok += "; " + notice
	}
	writeJSON(w, map[string]string{"ok": ok, "needs_restart": strings.Join(changed, ", ")})
}

// setInt applies an optional numeric global, reporting whether it changed.
func setInt(dst *int, v *int) bool {
	if v == nil || *dst == *v {
		return false
	}
	*dst = *v
	return true
}

// setStr applies an optional string global, reporting whether it changed.
func setStr(dst *string, v *string) bool {
	if v == nil || *dst == *v {
		return false
	}
	*dst = *v
	return true
}

// validListenAddr accepts host:port. An empty host is rejected — 0.0.0.0 is
// the explicit way to bind every interface.
func validListenAddr(s string) bool {
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n > 0 && n < 65536
}

// validUpstreamDNS accepts a bare IP or host:port; the daemon's ensurePort
// adds the default DNS port for the bare form at startup.
func validUpstreamDNS(s string) bool {
	if net.ParseIP(s) != nil {
		return true
	}
	return validListenAddr(s)
}

// selectionReq is the shared body of the mutation endpoints (each uses the
// field it needs; the rest must be absent or zero).
type selectionReq struct {
	Peer      string   `json:"peer"`
	On        *bool    `json:"on"`
	Domain    string   `json:"domain"`
	Hostname  string   `json:"hostname"`
	Resources []string `json:"resources"` // select-all: the whole set to add
}

// clientError marks a request-level problem (unknown peer, bad domain) so
// updateTailnet maps it to 400 instead of 500.
type clientError struct{ msg string }

func (e clientError) Error() string { return e.msg }

// updateTailnet is the common flow of the /tailnet/{name}/* mutations:
// resolve the tailnet, list its selectable peers, hand the mutable conf to
// fn, and commit through applyConfigUpdate (comment-preserving write +
// re-apply). Peer and domain problems are rejected before anything is
// written.
// updateTailnet is the shared body of the per-tailnet mutation endpoints.
// needsLive marks handlers that validate against the live peer list
// (select/forget): those still 404 on a parked tailnet. The config-only
// handlers (domain/hostname/allow-all) proceed on a parked one — the config
// entry is mutated and the next sync (or background busy retry) starts it.
func (d *Daemon) updateTailnet(w http.ResponseWriter, r *http.Request, needsLive bool, fn func(req selectionReq, tc *TailnetConf, peers []string) error, note func(req selectionReq) string) {
	name := r.PathValue("name")
	var req selectionReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	d.mu.Lock()
	tn := d.tailnetByName(name)
	known := d.tailnetNames()
	d.mu.Unlock()
	var peers []string
	if tn == nil {
		inConfig := d.tailnetInConfig(name)
		if needsLive || !inConfig {
			msg := "no such tailnet (known: " + strings.Join(known, ", ") + ")"
			if inConfig {
				msg = "tailnet is in the config but not running — `ts-multinet reload` retries it"
			}
			writeErr(w, http.StatusNotFound, msg)
			return
		}
		// parked, config-only mutation: peers stay nil; these handlers never
		// look at them
	} else {
		var err error
		if peers, err = d.peerShorts(r.Context(), tn); err != nil {
			writeErr(w, http.StatusServiceUnavailable, "tailnet status unavailable: "+err.Error())
			return
		}
	}
	notice, err := d.applyConfigUpdate(func(c *Config) error {
		tc := confByName(c, name)
		if tc == nil {
			return fmt.Errorf("tailnet %q vanished from config", name)
		}
		return fn(req, tc, peers)
	})
	if err != nil {
		var ce clientError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusBadRequest, ce.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ok := "config updated; selections re-applied"
	if note != nil {
		if extra := note(req); extra != "" {
			ok += "; " + extra
		}
	}
	if notice != "" {
		ok += "; " + notice
	}
	writeJSON(w, map[string]string{"ok": ok})
}

// handleSelect adds a peer to the tailnet's resources. The peer must be a
// live, non-Mullvad peer — the same names `peers` and selection use.
func (d *Daemon) handleSelect(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, true, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.Peer == "" {
			return clientError{"peer is required"}
		}
		if isServiceResource(req.Peer) {
			svcs, err := d.serviceList(r.Context(), d.tailnetByName(tc.Name))
			if err != nil {
				return clientError{fmt.Sprintf("advertised services unavailable on %s: %v", tc.Name, err)}
			}
			if _, ok := svcs[tailcfg.ServiceName(req.Peer)]; !ok {
				return clientError{fmt.Sprintf("unknown service %q (services: %s)", req.Peer, strings.Join(serviceNames(svcs), ", "))}
			}
		} else if !slices.Contains(peers, req.Peer) {
			return clientError{fmt.Sprintf("unknown peer %q (peers: %s)", req.Peer, strings.Join(peers, ", "))}
		}
		if !slices.Contains(tc.Resources, req.Peer) {
			tc.Resources = append(tc.Resources, req.Peer)
		}
		return nil
	}, nil)
}

// handleSelectAll adds a whole set of resources in one comment-preserving
// write — the UI's "select all". Entries validate exactly like /select
// (services must be advertised, peers must be live). allow_all is cleared so
// an existing select-everything config becomes an explicit list the user can
// then uncheck row by row.
func (d *Daemon) handleSelectAll(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, true, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if len(req.Resources) == 0 {
			return clientError{"resources is required"}
		}
		var svcs map[tailcfg.ServiceName]tailcfg.ServiceDetails
		for _, name := range req.Resources {
			if isServiceResource(name) {
				if svcs == nil {
					var err error
					if svcs, err = d.serviceList(r.Context(), d.tailnetByName(tc.Name)); err != nil {
						return clientError{fmt.Sprintf("advertised services unavailable on %s: %v", tc.Name, err)}
					}
				}
				if _, ok := svcs[tailcfg.ServiceName(name)]; !ok {
					return clientError{fmt.Sprintf("unknown service %q (services: %s)", name, strings.Join(serviceNames(svcs), ", "))}
				}
			} else if !slices.Contains(peers, name) {
				return clientError{fmt.Sprintf("unknown peer %q (peers: %s)", name, strings.Join(peers, ", "))}
			}
			if !slices.Contains(tc.Resources, name) {
				tc.Resources = append(tc.Resources, name)
			}
		}
		tc.AllowAll = false
		return nil
	}, nil)
}

// handleForget removes a peer from resources (any name — stale entries can
// be cleaned up even when the peer is gone) — except locked essentials,
// which must be unlocked first so an accidental click can't drop them.
func (d *Daemon) handleForget(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, true, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.Peer == "" {
			return clientError{"peer is required"}
		}
		if slices.Contains(tc.Locked, req.Peer) {
			return clientError{req.Peer + " is locked — unlock it first (`ts-multinet unlock " + tc.Name + " " + req.Peer + "`"}
		}
		// An auto rule would re-add it on the next apply — refuse and name the
		// rule, the same "unlock first" pattern as locked.
		if rule, err := d.autoRuleFor(r.Context(), d.tailnetByName(tc.Name), *tc, req.Peer); err != nil {
			return clientError{"could not check auto-select rules (tailnet status unavailable): " + err.Error()}
		} else if rule != "" {
			return clientError{fmt.Sprintf("%s is auto-selected by %s — remove the rule first (`ts-multinet auto %s off %s`)", req.Peer, rule, tc.Name, rule)}
		}
		tc.Resources = slices.DeleteFunc(tc.Resources, func(s string) bool { return s == req.Peer })
		return nil
	}, nil)
}

// handleLock pins (or releases) one selection as an essential: locked
// selections survive clear-all and block disabling or removing the tailnet.
// Locking also selects (every daemon write keeps locked ⊆ resources);
// unlocking releases the pin but keeps the selection — forget is separate.
func (d *Daemon) handleLock(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, true, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.Peer == "" {
			return clientError{"peer is required"}
		}
		if req.On == nil {
			return clientError{"body must be {\"peer\": \"...\", \"on\": true|false}"}
		}
		if !*req.On {
			tc.Locked = slices.DeleteFunc(tc.Locked, func(s string) bool { return s == req.Peer })
			return nil
		}
		// locking validates exactly like select: a live peer or an advertised
		// service — no pinning names that can't resolve
		if isServiceResource(req.Peer) {
			svcs, err := d.serviceList(r.Context(), d.tailnetByName(tc.Name))
			if err != nil {
				return clientError{fmt.Sprintf("advertised services unavailable on %s: %v", tc.Name, err)}
			}
			if _, ok := svcs[tailcfg.ServiceName(req.Peer)]; !ok {
				return clientError{fmt.Sprintf("unknown service %q (services: %s)", req.Peer, strings.Join(serviceNames(svcs), ", "))}
			}
		} else if !slices.Contains(peers, req.Peer) {
			return clientError{fmt.Sprintf("unknown peer %q (peers: %s)", req.Peer, strings.Join(peers, ", "))}
		}
		if !slices.Contains(tc.Resources, req.Peer) {
			tc.Resources = append(tc.Resources, req.Peer)
		}
		if !slices.Contains(tc.Locked, req.Peer) {
			tc.Locked = append(tc.Locked, req.Peer)
		}
		return nil
	}, func(req selectionReq) string {
		if req.On != nil && *req.On {
			return req.Peer + " locked — survives clear-all, blocks disabling the tailnet"
		}
		return req.Peer + " unlocked — still selected; forget unselects it"
	})
}

// handleAllowAll toggles selecting every non-Mullvad peer.
func (d *Daemon) handleAllowAll(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.On == nil {
			return clientError{"body must be {\"on\": true|false}"}
		}
		tc.AllowAll = *req.On
		return nil
	}, nil)
}

// handleAuto manages a tailnet's auto_select rules: tag:<glob> selects
// peers carrying a matching ACL tag and the services they host, host:<glob>
// peers by short name, svc:<glob>
// advertised services whose label matches. Rules are never validated against what exists right now —
// the point is that a tag or service can appear later — only for
// well-formedness; the reply says what they currently match so a typo'd
// glob surfaces at write time, not as a silent no-op.
func (d *Daemon) handleAuto(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		remove := req.On != nil && !*req.On
		if len(req.Resources) == 0 {
			if !remove {
				return clientError{"body must be {\"resources\": [\"tag:x\"|\"host:glob\"|\"svc:glob\", …]} to add, {\"on\": false, \"resources\": […]} to remove, or {\"on\": false} to clear"}
			}
			tc.AutoSelect = nil // off with no rules: clear them all
			return nil
		}
		for _, rule := range req.Resources {
			norm, err := normalizeAutoRule(rule)
			if err != nil {
				return clientError{err.Error()}
			}
			if remove {
				tc.AutoSelect = slices.DeleteFunc(tc.AutoSelect, func(s string) bool { return s == norm })
			} else if !slices.Contains(tc.AutoSelect, norm) {
				tc.AutoSelect = append(tc.AutoSelect, norm)
			}
		}
		return nil
	}, func(req selectionReq) string {
		return d.autoRulesNote(r.Context(), name)
	})
}

// autoNoteMax caps how many matched names autoRulesNote spells out.
const autoNoteMax = 8

// autoRulesNote is the auto mutations' "what did that do": the rules plus
// what they currently select. Best effort — a tailnet that isn't running or
// a discovery hiccup degrades to naming the rules, never to an error: the
// write already succeeded.
func (d *Daemon) autoRulesNote(ctx context.Context, name string) string {
	conf := d.confFor(name)
	if len(conf.AutoSelect) == 0 {
		return "auto-select rules cleared"
	}
	rules := strings.Join(conf.AutoSelect, ", ")
	d.mu.Lock()
	tn := d.tailnetByName(name)
	d.mu.Unlock()
	if tn == nil {
		return "rules: " + rules + " — apply when the tailnet starts"
	}
	var matches []string
	if tagsByShort, err := d.peerTagsByShort(ctx, tn); err == nil {
		for short, tags := range tagsByShort {
			if autoPeerRule(conf.AutoSelect, short, tags) != "" {
				matches = append(matches, short)
			}
		}
	}
	if svcs, err := d.serviceList(ctx, tn); err == nil {
		hostTags := d.svcTagsFor(ctx, tn, svcs)
		for _, name := range serviceNames(svcs) {
			sn := tailcfg.ServiceName(name)
			if autoSvcRule(conf.AutoSelect, name, svcs[sn], hostTags[sn]) != "" {
				matches = append(matches, name)
			}
		}
	}
	sort.Strings(matches)
	if len(matches) == 0 {
		return "rules: " + rules + " — match nothing yet (a later host, tag or service lands automatically)"
	}
	// a broad rule can match hundreds — the note is a confirmation, not the
	// listing (the peers/services tables are), so name a handful and count
	if n := len(matches); n > autoNoteMax {
		return fmt.Sprintf("rules: %s — currently select %d: %s, … (+%d more)", rules, n, strings.Join(matches[:autoNoteMax], ", "), n-autoNoteMax)
	}
	return "rules: " + rules + " — currently select: " + strings.Join(matches, ", ")
}

// autoRuleFor returns the auto_select rule that would keep selecting name
// (a peer short name or svc: service) right now — forgetting something a
// rule re-adds on the next apply would only look broken, so forget refuses
// and names the rule. Services match by glob or advertised ports; peers by
// host: glob or their live tags.
func (d *Daemon) autoRuleFor(ctx context.Context, tn *Tailnet, conf TailnetConf, name string) (string, error) {
	if isServiceResource(name) {
		var svcs map[tailcfg.ServiceName]tailcfg.ServiceDetails
		if tn != nil {
			if s, err := d.serviceList(ctx, tn); err == nil {
				svcs = s
			}
		}
		sn := tailcfg.ServiceName(name)
		return autoSvcRule(conf.AutoSelect, name, svcs[sn], d.svcTagsFor(ctx, tn, svcs)[sn]), nil
	}
	if tn == nil {
		return autoPeerRule(conf.AutoSelect, name, nil), nil // not running: no live tags, host: globs still apply
	}
	tagsByShort, err := d.peerTagsByShort(ctx, tn)
	if err != nil {
		return "", err
	}
	return autoPeerRule(conf.AutoSelect, name, tagsByShort[name]), nil
}

// handleAuthKey stores an auth key for the tailnet — tagged-device /
// automation enrollment with no browser flow (the key carries the tag). tsnet
// reads AuthKey at start, so a parked tailnet enrolls via syncTailnets' start
// pass; a live one is restarted to use it — but only when not already
// Running (enrolled; the key waits for a future login-needing start). The key
// never leaves the daemon: GET /config serves it redacted.
func (d *Daemon) handleAuthKey(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		AuthKey string `json:"auth_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	key := strings.TrimSpace(req.AuthKey)
	if key == "" {
		writeErr(w, http.StatusBadRequest, "body must be {\"auth_key\": \"tskey-auth-…\"} — an empty key is a no-op; rotate by sending a new one")
		return
	}
	d.mu.Lock()
	wasLive := d.tailnetByName(name) != nil
	d.mu.Unlock()

	notice, err := d.applyConfigUpdate(func(c *Config) error {
		tc := confByName(c, name)
		if tc == nil {
			return clientError{"no such tailnet (known: " + strings.Join(d.tailnetNames(), ", ") + ")"}
		}
		tc.AuthKey = key
		return nil
	})
	if err != nil {
		var ce clientError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusBadRequest, ce.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	d.mu.Lock()
	tn := d.tailnetByName(name)
	state := ""
	if tn != nil {
		state, _ = tn.status()
	}
	d.mu.Unlock()
	if wasLive && tn != nil && state != "Running" {
		if rerr := d.restartTailnet(name); rerr != nil {
			notice = strings.TrimSpace(notice + "; key stored, but the enroll restart failed: " + rerr.Error())
		} else {
			notice = strings.TrimSpace(notice + "; restarted to enroll with the key")
		}
	}
	writeJSON(w, map[string]string{"ok": notice + " — the key is stored server-side and never displayed again"})
}

// handleEnabled turns a tailnet off/on without unprovisioning anything: off
// stops the node (state dir and login kept — re-enabling goes straight back
// to Running), on starts it again. This is the config's `enabled` flag,
// exposed as a toggle; disabled tailnets stay visible in /status as
// "disabled" (vs "parked" = failed start).
func (d *Daemon) handleEnabled(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.On == nil {
			return clientError{"body must be {\"on\": true|false}"}
		}
		on := *req.On
		// locked essentials ride this tailnet: disabling it would drop them,
		// so the disable is refused until they're unlocked
		if !on && len(tc.Locked) > 0 {
			return clientError{fmt.Sprintf("tailnet has locked selections (%s) — unlock them first (`ts-multinet unlock %s <name>`)", strings.Join(tc.Locked, ", "), tc.Name)}
		}
		tc.Enabled = &on
		return nil
	}, func(req selectionReq) string {
		if req.On != nil && *req.On {
			return "tailnet enabled — starting with kept node state"
		}
		return "tailnet disabled — node stopped, state and login kept"
	})
}

// handleReportPosture changes consent without requiring a working peer/status
// query. syncTailnets restarts only this node to apply the preference, keeping
// its identity; disabled nodes stay disabled and apply it on their next start.
func (d *Daemon) handleReportPosture(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.On == nil {
		writeErr(w, http.StatusBadRequest, "body must be {\"on\": true|false}")
		return
	}
	notice, err := d.applyConfigUpdate(func(c *Config) error {
		tc := confByName(c, r.PathValue("name"))
		if tc == nil {
			return clientError{"no such tailnet"}
		}
		tc.ReportPosture = *req.On
		return nil
	})
	if err != nil {
		var ce clientError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusNotFound, ce.msg)
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	ok := "device posture reporting disabled; previously collected identifiers and integration attributes may remain in the admin console"
	if *req.On {
		ok = "device posture reporting enabled for this tailnet; enable Device Identity Collection and the Fleet integration in its admin console, then wait for sync"
	}
	if notice != "" {
		ok += "; " + notice
	}
	writeJSON(w, map[string]string{"ok": ok})
}

// handleNativeDNS toggles whether this tailnet's native MagicDNS name
// (host.tailXXXX.ts.net) is ALSO written to the /etc/hosts managed block.
// DNS resolution is untouched — the responder and the resolved routing domains
// keep answering both spellings either way. Off by default so the hosts block
// (which drives shell hostname completion) offers one deterministic spelling.
func (d *Daemon) handleNativeDNS(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.On == nil {
			return clientError{"body must be {\"on\": true|false}"}
		}
		tc.NativeDNS = *req.On
		return nil
	}, func(req selectionReq) string {
		if req.On != nil && *req.On {
			return "native MagicDNS name added to the hosts block (completion offers both spellings)"
		}
		return "native MagicDNS name removed from the hosts block — completion offers <host>.<domain> only"
	})
}

// handleDomainHosts toggles whether this tailnet's hosts-block entries always
// carry the .<domain> suffix. Default off: unique names are written bare (like
// any other /etc/hosts line), and a name two tailnets share is qualified
// automatically — DNS resolution is unaffected either way.
func (d *Daemon) handleDomainHosts(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.On == nil {
			return clientError{"body must be {\"on\": true|false}"}
		}
		tc.DomainHosts = *req.On
		return nil
	}, func(req selectionReq) string {
		if req.On != nil && *req.On {
			return "host entries now always carry .<domain>"
		}
		return "host entries bare again (a name two tailnets share still gets qualified)"
	})
}

// handleDomain sets the tailnet's friendly DNS suffix (my-server.<domain>);
// an empty string removes the override, falling back to the tailnet name.
func (d *Daemon) handleDomain(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.Domain != "" && !validDomain(req.Domain) {
			return clientError{fmt.Sprintf("invalid domain %q: lowercase labels of [a-z0-9-], 1-63 chars each, 253 total", req.Domain)}
		}
		tc.Domain = req.Domain
		return nil
	}, func(req selectionReq) string {
		// cleared domains fall back to the (possibly short) name — warn on that too
		domain := orDefault(req.Domain, slugify(strings.SplitN(r.PathValue("name"), ".", 2)[0]))
		return tldWarning(domain)
	})
}

// handleHostname sets the node name reported inside the tailnet (default
// ts-multinet-<slug>). Applying it restarts just that tailnet — node state
// persists, so no new browser login.
func (d *Daemon) handleHostname(w http.ResponseWriter, r *http.Request) {
	d.updateTailnet(w, r, false, func(req selectionReq, tc *TailnetConf, peers []string) error {
		if req.Hostname != "" && !validDomain(req.Hostname) {
			return clientError{fmt.Sprintf("invalid hostname %q: lowercase labels of [a-z0-9-], 1-63 chars each", req.Hostname)}
		}
		tc.Hostname = req.Hostname
		return nil
	}, nil)
}

// domainRE matches a lowercase DNS name: labels of 1-63 [a-z0-9-] that
// neither start nor end with a hyphen, dot-separated.
var domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

func validDomain(s string) bool {
	return len(s) <= 253 && domainRE.MatchString(s)
}

// structuralReq is the body of the structural field edits (cidr/tun).
type structuralReq struct {
	CIDR string `json:"cidr"`
	TUN  string `json:"tun"`
}

// updateStructural runs a structural (stop/start) tailnet edit: cidr and tun
// need the whole config for overlap/clash checks, so unlike updateTailnet this
// goes straight through applyConfigUpdate. Works on parked tailnets too.
func (d *Daemon) updateStructural(w http.ResponseWriter, r *http.Request, okMsg string, fn func(*Config, *TailnetConf, structuralReq) error) {
	name := r.PathValue("name")
	var req structuralReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	notice, err := d.applyConfigUpdate(func(c *Config) error {
		tc := confByName(c, name)
		if tc == nil {
			return clientError{fmt.Sprintf("no such tailnet %q", name)}
		}
		return fn(c, tc, req)
	})
	if err != nil {
		var ce clientError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusBadRequest, ce.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	ok := okMsg + "; the tailnet restarts to apply it (node state and login kept)"
	if notice != "" {
		ok += "; " + notice
	}
	writeJSON(w, map[string]string{"ok": ok})
}

// handleCIDR changes a tailnet's synthetic range (must stay inside
// 198.18.0.0/15 and not overlap another tailnet).
func (d *Daemon) handleCIDR(w http.ResponseWriter, r *http.Request) {
	d.updateStructural(w, r, "cidr updated", func(c *Config, tc *TailnetConf, req structuralReq) error {
		if req.CIDR == "" {
			return clientError{"cidr is required"}
		}
		if tc.CIDR == req.CIDR {
			return nil // no-op: keep it idempotent
		}
		if err := checkCIDR(req.CIDR, c, tc.Name); err != nil {
			return clientError{err.Error()}
		}
		tc.CIDR = req.CIDR
		return nil
	})
}

// handleTUN changes a tailnet's TUN device name (IFNAMSIZ limit, no clash
// with another configured tailnet).
func (d *Daemon) handleTUN(w http.ResponseWriter, r *http.Request) {
	d.updateStructural(w, r, "tun updated", func(c *Config, tc *TailnetConf, req structuralReq) error {
		if req.TUN == "" {
			return clientError{"tun is required"}
		}
		if tc.TUN == req.TUN {
			return nil
		}
		if err := checkTUN(req.TUN, c, tc.Name); err != nil {
			return clientError{err.Error()}
		}
		tc.TUN = req.TUN
		return nil
	})
}

// tldWarning flags friendly domains that collide with public TLD space: a
// single label of ≤4 chars (dev, app, io, ai, sh, me, tv, so, to, co…) is
// very likely a real gTLD. With the alias fall-through, unknown names under
// it still resolve publicly — only names matching a peer's short name shadow
// public domains — so this informs rather than blocks.
func tldWarning(domain string) string {
	if domain == "" || strings.Contains(domain, ".") || len(domain) > 4 {
		return ""
	}
	return fmt.Sprintf("warning: \"%s\" is short enough to be a public TLD (*.%s) — unknown names still resolve publicly, but peer names shadow public ones", domain, domain)
}

// validTailnetName accepts any printable name that is safe as a state-dir
// path component and a URL segment. DNS-safety is not required here: the
// friendly domain and the node hostname are derived via slugify.
func validTailnetName(s string) bool {
	if s == "" || len(s) > 63 || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\\x00\n\r\t")
}

// slugify derives a DNS-safe label from a free-form tailnet name: anything
// that isn't [a-z0-9] becomes '-', runs collapse, edges trim, empty → "tailnet".
func slugify(s string) string {
	var b strings.Builder
	hyphen := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			hyphen = false
		default:
			if !hyphen {
				b.WriteByte('-')
				hyphen = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 { // slug output is pure ASCII, so a byte slice is safe
		out = strings.Trim(out[:63], "-")
	}
	if out == "" {
		return "tailnet"
	}
	return out
}

// handleAddTailnet adds a tailnet at runtime: cidr/tun are optional and
// picked free when omitted (next /24 in 198.18.0.0/15, first free tsm<N>).
// The entry lands in the config (comments elsewhere survive) and starts
// immediately — a fresh tailnet boots into NeedsLogin, so the next step is
// `ts-multinet login <name>` or the web UI's login button.
func (d *Daemon) handleAddTailnet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     string `json:"name"`
		CIDR     string `json:"cidr"`
		TUN      string `json:"tun"`
		Domain   string `json:"domain"`
		Hostname string `json:"hostname"`
		AuthKey  string `json:"auth_key"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
		writeErr(w, http.StatusBadRequest, "body must be {\"name\": \"...\", \"cidr\"?, \"tun\"?, \"domain\"?}")
		return
	}
	req.Name = strings.TrimSpace(req.Name) // casing is kept — the name is an identity label, not a DNS label
	if !validTailnetName(req.Name) {
		writeErr(w, http.StatusBadRequest, "invalid name "+strconv.Quote(req.Name)+": printable, no slashes, 1-63 chars — a DNS-safe domain and node hostname are generated from it")
		return
	}
	if req.Domain != "" && !validDomain(req.Domain) {
		writeErr(w, http.StatusBadRequest, "invalid domain "+strconv.Quote(req.Domain))
		return
	}
	if req.Hostname != "" && !validDomain(req.Hostname) {
		writeErr(w, http.StatusBadRequest, "invalid hostname "+strconv.Quote(req.Hostname)+": lowercase labels of [a-z0-9-], 1-63 chars each")
		return
	}

	tc, err := func() (TailnetConf, error) {
		d.cfgMu.Lock()
		defer d.cfgMu.Unlock()
		cfg, err := loadConfig(d.cfgPath)
		if err != nil {
			return TailnetConf{}, err
		}
		if confByName(cfg, req.Name) != nil {
			return TailnetConf{}, clientError{fmt.Sprintf("tailnet %q already exists", req.Name)}
		}
		cidr := req.CIDR
		if cidr == "" {
			if cidr, err = nextFreeCIDR(cfg); err != nil {
				return TailnetConf{}, clientError{err.Error()}
			}
		} else if err := checkCIDR(cidr, cfg, ""); err != nil {
			return TailnetConf{}, clientError{err.Error()}
		}
		tun := req.TUN
		if tun == "" {
			if tun, err = firstFreeTUN(cfg); err != nil {
				return TailnetConf{}, clientError{err.Error()}
			}
		} else if len(tun) > 15 {
			return TailnetConf{}, clientError{fmt.Sprintf("tun name %q exceeds 15 chars", tun)}
		}
		domain := req.Domain
		if domain == "" {
			domain = slugify(req.Name) // pre-populate the friendly suffix; still editable
		}
		return TailnetConf{Name: req.Name, CIDR: cidr, TUN: tun, Domain: domain, Hostname: req.Hostname, AuthKey: strings.TrimSpace(req.AuthKey)}, nil
	}()
	if err != nil {
		var ce clientError
		if errors.As(err, &ce) {
			writeErr(w, http.StatusBadRequest, ce.msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	notice, err := d.applyConfigUpdate(func(c *Config) error {
		c.Tailnets = append(c.Tailnets, tc)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	res := map[string]string{"name": tc.Name, "cidr": tc.CIDR, "tun": tc.TUN}
	if tc.AuthKey != "" {
		res["ok"] = "tailnet added with an auth key — enrolling without a browser (tagged per the key)"
		res["auth_key_set"] = "true"
	} else {
		res["ok"] = "tailnet added and started — `login` next"
	}
	if tc.Domain != "" {
		res["domain"] = tc.Domain
	}
	if w := tldWarning(tc.Domain); w != "" {
		res["ok"] += "; " + w
	}
	if notice != "" {
		res["ok"] += "; " + notice
	}
	writeJSON(w, res)
}

// syntheticRange is the RFC 2544 benchmark space every per-tailnet range is
// carved from — never seen in real traffic, so a plain route per TUN works.
var syntheticRange = mustCIDR("198.18.0.0/15")

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// checkCIDR validates a user-supplied cidr: IPv4, inside the synthetic range,
// and not overlapping any configured tailnet's range.
func checkCIDR(cidr string, cfg *Config, exclude string) error {
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil || ip.To4() == nil {
		return fmt.Errorf("invalid IPv4 cidr %q", cidr)
	}
	if !syntheticRange.Contains(ipnet.IP) {
		return fmt.Errorf("cidr %s is outside the synthetic range 198.18.0.0/15", cidr)
	}
	for _, tc := range cfg.Tailnets {
		if exclude != "" && strings.EqualFold(tc.Name, exclude) {
			continue // editing a tailnet: its own range is not an overlap
		}
		if _, used, err := net.ParseCIDR(tc.CIDR); err == nil && (used.Contains(ipnet.IP) || ipnet.Contains(used.IP)) {
			return fmt.Errorf("cidr %s overlaps tailnet %q (%s)", cidr, tc.Name, tc.CIDR)
		}
	}
	return nil
}

// checkTUN validates a device name: the kernel's IFNAMSIZ limit and no clash
// with another configured tailnet (exclude is the tailnet being edited).
func checkTUN(tun string, cfg *Config, exclude string) error {
	if tun == "" || len(tun) > 15 {
		return fmt.Errorf("tun name %q must be 1-15 chars", tun)
	}
	for _, tc := range cfg.Tailnets {
		if exclude != "" && strings.EqualFold(tc.Name, exclude) {
			continue
		}
		if strings.EqualFold(tc.TUN, tun) {
			return fmt.Errorf("tun %q is already used by tailnet %q", tun, tc.Name)
		}
	}
	return nil
}

// nextFreeCIDR scans 198.18.0.0/15 for the first /24 no configured tailnet
// uses, in the order the example documents (198.18.1.0/24, .2.0/24, …).
func nextFreeCIDR(cfg *Config) (string, error) {
	probe := &net.IPNet{IP: net.IPv4(198, 18, 1, 0).To4(), Mask: net.CIDRMask(24, 32)}
	for i := 0; i < 512; i++ { // 198.18.1.0 .. 198.19.255.0 minus the broadcast-ish edges
		if err := checkCIDR(probe.String(), cfg, ""); err == nil {
			return probe.String(), nil
		}
		probe.IP[2]++
		if probe.IP[2] == 0 { // wrapped into the next /16
			probe.IP[1]++
		}
	}
	return "", fmt.Errorf("no free /24 left in 198.18.0.0/15")
}

// firstFreeTUN picks the first unused tsm<N> (kernel limit: 15 chars, so N
// stays two digits).
func firstFreeTUN(cfg *Config) (string, error) {
	used := make(map[string]bool, len(cfg.Tailnets))
	for _, tc := range cfg.Tailnets {
		used[tc.TUN] = true
	}
	for n := 0; n < 100; n++ {
		name := fmt.Sprintf("tsm%d", n)
		if !used[name] {
			return name, nil
		}
	}
	return "", fmt.Errorf("no free tsm<N> name")
}

// probePeers dials each online peer's ports over the tailnet, returning the open
// ports per IP. Concurrency-limited so big tailnets don't fan out unboundedly.
func probePeers(ctx context.Context, dial dialFunc, peers []*ipnstate.PeerStatus, ports []int) map[string][]int {
	if len(ports) == 0 {
		return nil
	}
	type result struct {
		ip   string
		port int
	}
	sem := make(chan struct{}, 32)
	results := make(chan result, 256)
	var wg sync.WaitGroup
	for _, p := range peers {
		if !p.Online || len(p.TailscaleIPs) == 0 {
			continue
		}
		ip := p.TailscaleIPs[0].String()
		for _, port := range ports {
			wg.Add(1)
			go func(ip string, port int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				dctx, cancel := context.WithTimeout(ctx, probeTimeout)
				defer cancel()
				if c, err := dial(dctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port))); err == nil {
					c.Close()
					results <- result{ip, port}
				}
			}(ip, port)
		}
	}
	go func() { wg.Wait(); close(results) }()

	open := map[string][]int{}
	for r := range results {
		open[r.ip] = append(open[r.ip], r.port)
	}
	for ip := range open {
		sort.Ints(open[ip])
	}
	return open
}

func shortName(dnsName, suffix string) string {
	return strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(dnsName), "."), "."+suffix)
}
