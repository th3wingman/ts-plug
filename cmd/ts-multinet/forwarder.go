// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

const nicID = 1

// dialFunc is the tailnet egress. *tsnet.Server.Dial satisfies it.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// resolveFunc maps a tailnet FQDN to its real tailnet IP (e.g. 100.x.y.z) using
// that tailnet's own peer list — NOT the system resolver. Dialing by name would
// re-enter our hijacked DNS responder and loop straight back into this TUN.
type resolveFunc func(ctx context.Context, host string) (string, bool)

// pingFunc probes real reachability of a tailnet IP, returning RTT on success.
type pingFunc func(ctx context.Context, ip netip.Addr) (time.Duration, bool)

// forwarder runs a userspace TCP/IP stack on one TUN fd. TCP and UDP flows are
// resolved to a real tailnet IP and re-dialed over the tailnet; ICMP echo is
// proxied via a tailnet ping and answered by hand.
type forwarder struct {
	name    string
	tun     *os.File
	mtu     uint32
	reg     *registry
	dial    dialFunc
	resolve resolveFunc
	ping    pingFunc
	m       *tailnetMetrics // counters by tailnet name: a restarted forwarder keeps adding to the same set

	stack *stack.Stack
	ep    *channel.Endpoint
}

func newForwarder(name string, tun *os.File, mtu uint32, reg *registry, dial dialFunc, resolve resolveFunc, ping pingFunc) *forwarder {
	return &forwarder{name: name, tun: tun, mtu: mtu, reg: reg, dial: dial, resolve: resolve, ping: ping, m: reg.metricsFor(name)}
}

func (f *forwarder) run(ctx context.Context) error {
	f.stack = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	f.ep = channel.New(512, f.mtu, "")
	if err := f.stack.CreateNIC(nicID, f.ep); err != nil {
		return fmt.Errorf("CreateNIC: %v", err)
	}
	// Accept packets for any destination routed to this TUN, and let the stack
	// source replies from those (unowned) addresses.
	f.stack.SetPromiscuousMode(nicID, true)
	f.stack.SetSpoofing(nicID, true)
	f.stack.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: nicID},
		{Destination: header.IPv6EmptySubnet, NIC: nicID},
	})

	tcpFwd := tcp.NewForwarder(f.stack, 0, 2048, f.handle)
	f.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)
	f.setupUDP() // udp.go

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The two pumps are the datapath. If either dies (TUN error), the sibling has
	// to stop too, and run has to report it: silently living on with a half-dead
	// pump is exactly the "connectivity never came back" failure.
	errc := make(chan error, 2)
	go func() { errc <- f.tunToStack(ctx) }()
	go func() { errc <- f.stackToTun(ctx) }()

	var err error
	remaining := 2
	select {
	case <-ctx.Done():
	case err = <-errc:
		remaining--
	}
	cancel()
	// openTUN uses O_NONBLOCK so Go's poller can interrupt a blocked read
	// on Close. Join both pumps before reporting teardown complete.
	f.tun.Close()
	for range remaining {
		<-errc
	}
	f.ep.Close()
	f.stack.Close()
	return err
}

// tunToStack reads IP packets off the TUN and injects them into the stack.
func (f *forwarder) tunToStack(ctx context.Context) error {
	buf := make([]byte, int(f.mtu)+128)
	for {
		n, err := f.tun.Read(buf)
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("tun read", "tailnet", f.name, "err", err)
			}
			return err
		}
		if n == 0 {
			continue
		}
		f.m.pktsOut.Add(1)
		var proto tcpip.NetworkProtocolNumber
		switch buf[0] >> 4 {
		case 4:
			// ICMPv4 echo is proxied out-of-band (icmp.go), not via the stack.
			if isICMPv4Echo(buf[:n]) {
				pktCopy := append([]byte(nil), buf[:n]...)
				go f.handleICMPv4Echo(pktCopy)
				continue
			}
			proto = header.IPv4ProtocolNumber
		case 6:
			proto = header.IPv6ProtocolNumber
		default:
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(buf[:n]),
		})
		f.ep.InjectInbound(proto, pkt)
		pkt.DecRef()
	}
}

// stackToTun writes packets the stack emits back out the TUN.
func (f *forwarder) stackToTun(ctx context.Context) error {
	for {
		pkt := f.ep.ReadContext(ctx)
		if pkt == nil { // context cancelled
			return nil
		}
		_, err := f.tun.Write(pkt.ToView().AsSlice())
		pkt.DecRef()
		if err != nil {
			if ctx.Err() == nil {
				slog.Error("tun write", "tailnet", f.name, "err", err)
			}
			return err
		}
		f.m.pktsIn.Add(1)
	}
}

// handle dials the original hostname over the tailnet first and only then
// accepts the inbound SYN, so the app's connect() reflects the real peer: a
// failed dial is a reset (connection refused), not a connect that succeeds
// and then EOFs. gVisor runs each request on its own goroutine and ignores
// SYN retransmits while it is pending, so dialing here blocks nothing else.
func (f *forwarder) handle(req *tcp.ForwarderRequest) {
	id := req.ID()
	dstIP := net.IP(id.LocalAddress.AsSlice())
	dstPort := id.LocalPort

	host, ok := f.reg.lookup(dstIP)
	if !ok {
		slog.Warn("no name for synthetic dst", "tailnet", f.name, "ip", dstIP)
		f.m.tcpFailed.Add(1)
		req.Complete(true) // RST
		return
	}

	remote, target, ok := f.dialTailnet(host, dstPort)
	if !ok {
		f.m.tcpFailed.Add(1)
		req.Complete(true) // RST: the app sees connection refused
		return
	}

	var wq waiter.Queue
	ep, tcpErr := req.CreateEndpoint(&wq)
	if tcpErr != nil {
		slog.Error("CreateEndpoint", "tailnet", f.name, "err", tcpErr)
		remote.Close()
		f.m.tcpFailed.Add(1)
		req.Complete(true)
		return
	}
	req.Complete(false)
	f.m.tcpConns.Add(1)

	slog.Info("proxying", "tailnet", f.name, "host", host, "via", target)
	go f.splice(gonet.NewTCPConn(&wq, ep), remote)
}

// dialTailnet resolves host to its real tailnet IP via the peer list and dials
// it. Every failure is logged here; ok=false means the caller should reset.
func (f *forwarder) dialTailnet(host string, port uint16) (remote net.Conn, target string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ip, ok := f.resolve(ctx, host)
	if !ok {
		slog.Warn("no tailnet IP for host", "tailnet", f.name, "host", host)
		return nil, "", false
	}
	// Never dial back into a synthetic range — that's the feedback loop.
	if f.reg.isSynthetic(net.ParseIP(ip)) {
		slog.Error("resolved to synthetic IP; refusing to loop", "tailnet", f.name, "host", host, "ip", ip)
		return nil, "", false
	}

	target = net.JoinHostPort(ip, strconv.Itoa(int(port)))
	remote, err := f.dial(ctx, "tcp", target)
	if err != nil {
		slog.Warn("tailnet dial failed", "tailnet", f.name, "host", host, "target", target, "err", err)
		return nil, target, false
	}
	return remote, target, true
}

// splice copies both ways until either side finishes, then closes both.
func (f *forwarder) splice(local, remote net.Conn) {
	f.m.tcpActive.Add(1)
	defer f.m.tcpActive.Add(-1)
	defer local.Close()
	defer remote.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(remote, countReader{local, &f.m.tcpOut}); done <- struct{}{} }()
	go func() { io.Copy(local, countReader{remote, &f.m.tcpIn}); done <- struct{}{} }()
	<-done
}
