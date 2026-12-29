// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package boot

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/gomaxprocs"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/socket/netfilter"
	"gvisor.dev/gvisor/pkg/sentry/socket/plugin"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/link/fdbased"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/link/qdisc/fifo"
	"gvisor.dev/gvisor/pkg/tcpip/link/qdisc/tbf"
	"gvisor.dev/gvisor/pkg/tcpip/link/sniffer"
	"gvisor.dev/gvisor/pkg/tcpip/link/xdp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
	"gvisor.dev/gvisor/runsc/config"
)

// Network exposes methods that can be used to configure a network stack.
type Network struct {
	Stack  *stack.Stack
	Kernel *kernel.Kernel

	// PluginStack is a third-party network stack to use in place of
	// netstack when non-nil.
	PluginStack plugin.PluginStack
}

func toTcpipRoute(r *sentryapi.Route, id tcpip.NICID) (tcpip.Route, error) {
	if !r.Destination.IsValid() {
		return tcpip.Route{}, fmt.Errorf("invalid route destination %s", r.Destination)
	}
	if r.Destination != r.Destination.Masked() {
		return tcpip.Route{}, fmt.Errorf("route destination %s has host bits set", r.Destination)
	}
	return tcpip.Route{
		Destination: r.Destination,
		Gateway:     r.Gateway,
		NIC:         id,
		MTU:         r.MTU,
	}, nil
}

// InitPluginStack initializes plugin network stack.
// It will invoke Init() that is registered by current plugin stack.
func (n *Network) InitPluginStack(args *sentryapi.InitPluginStackArgs, _ *struct{}) error {
	pluginStack := n.PluginStack
	if pluginStack == nil {
		return fmt.Errorf("plugin stack is not registered")
	}

	fdNum := len(args.FilePayload.Files)
	fds := make([]int, fdNum)
	for i := 0; i < fdNum; i++ {
		oldFD := args.FilePayload.Files[i].Fd()
		if newFD, err := syscall.Dup(int(oldFD)); err != nil {
			return fmt.Errorf("failed to dup FD")
		} else {
			fds[i] = newFD
		}
	}

	return pluginStack.Init(&plugin.InitStackArgs{
		InitStr: args.InitStr,
		FDs:     fds,
	})
}

// CreateLinksAndRoutes creates links and routes in a network stack.  It should
// only be called once.
func (n *Network) CreateLinksAndRoutes(args *sentryapi.CreateLinksAndRoutesArgs, _ *struct{}) error {
	if len(args.FDBasedLinks) > 0 && len(args.XDPLinks) > 0 {
		return fmt.Errorf("received both fdbased and XDP links, but only one can be used at a time")
	}
	wantFDs := 0
	for _, l := range args.FDBasedLinks {
		wantFDs += l.NumChannels
	}
	for _, link := range args.XDPLinks {
		// We have to keep several FDs alive when the sentry is
		// responsible for binding, but when runsc binds we only expect
		// the AF_XDP socket itself.
		switch v := link.Bind; v {
		case sentryapi.BindSentry:
			wantFDs += 4
		case sentryapi.BindRunsc:
			wantFDs++
		default:
			return fmt.Errorf("unknown bind value: %d", v)
		}
	}
	if args.PCAP {
		wantFDs++
	}
	if args.NATBlob {
		wantFDs++
	}
	if got := len(args.FilePayload.Files); got != wantFDs {
		return fmt.Errorf("args.FilePayload.Files has %d FDs but we need %d entries based on FDBasedLinks, XDPLinks, and PCAP", got, wantFDs)
	}

	nicids := make(map[string]tcpip.NICID)

	// Collect routes from all links.
	var routes []tcpip.Route

	// Loopback normally appear before other interfaces.
	for _, link := range args.LoopbackLinks {
		nicID := n.Stack.NextNICID()
		nicids[link.Name] = nicID

		var linkEP stack.LinkEndpoint
		linkEP = ethernet.NewWithNetworkMTU(loopback.New())
		if args.LogPackets {
			linkEP = sniffer.New(linkEP)
		}

		log.Infof("Enabling loopback interface %q with id %d on addresses %+v", link.Name, nicID, link.Addresses)
		opts := stack.NICOptions{
			Name:               link.Name,
			Multicast:          link.Multicast,
			DeliverLinkPackets: true,
		}
		if err := n.createNICWithAddrs(nicID, linkEP, opts, link.Addresses); err != nil {
			return err
		}

		// Collect the routes from this link.
		for _, r := range link.Routes {
			route, err := toTcpipRoute(&r, nicID)
			if err != nil {
				return err
			}
			routes = append(routes, route)
		}
	}

	// Setup fdbased or XDP links.
	fdOffset := 0
	if len(args.FDBasedLinks) > 0 {
		// Choose a dispatch mode.
		// Testing has shown that RecvMMsg is the fastest. Attempts to use
		// the PacketMMap dispatcher have failed to result in higher throughput.
		dispatchMode := fdbased.RecvMMsg

		for _, link := range args.FDBasedLinks {
			nicID := n.Stack.NextNICID()
			nicids[link.Name] = nicID

			FDs := make([]int, 0, link.NumChannels)
			for j := 0; j < link.NumChannels; j++ {
				// Copy the underlying FD.
				oldFD := args.FilePayload.Files[fdOffset].Fd()
				newFD, err := unix.Dup(int(oldFD))
				if err != nil {
					return fmt.Errorf("failed to dup FD %v: %v", oldFD, err)
				}
				FDs = append(FDs, newFD)
				fdOffset++
			}
			mac := tcpip.LinkAddress(link.LinkAddress)

			linkEP, err := fdbased.New(&fdbased.Options{
				FDs:                  FDs,
				MTU:                  uint32(link.MTU),
				EthernetHeader:       mac != "" && !link.IsProxy,
				Address:              mac,
				PacketDispatchMode:   dispatchMode,
				GSOMaxSize:           link.GSOMaxSize,
				GVisorGSOEnabled:     link.GVisorGSOEnabled,
				TXChecksumOffload:    link.TXChecksumOffload,
				RXChecksumOffload:    link.RXChecksumOffload,
				GRO:                  link.GVisorGRO,
				ProcessorsPerChannel: link.ProcessorsPerChannel,
				IsPacketSocket:       link.IsPacket,
				PreConfigured:        link.PreConfigured,
			})
			if err != nil {
				return err
			}

			// Setup packet logging if requested.
			if args.PCAP {
				newFD, err := unix.Dup(int(args.FilePayload.Files[fdOffset].Fd()))
				if err != nil {
					return fmt.Errorf("failed to dup pcap FD: %v", err)
				}
				const packetTruncateSize = 4096
				linkEP, err = sniffer.NewWithWriter(linkEP, os.NewFile(uintptr(newFD), "pcap-file"), packetTruncateSize)
				if err != nil {
					return fmt.Errorf("failed to create PCAP logger: %v", err)
				}
				fdOffset++
			} else if args.LogPackets {
				linkEP = sniffer.New(linkEP)
			}

			var qDisc stack.QueueingDiscipline
			switch link.QDisc {
			case config.QDiscNone:
			case config.QDiscFIFO:
				log.Infof("Enabling FIFO QDisc on %q", link.Name)
				qDisc = fifo.New(linkEP, gomaxprocs.Base(), 1000)
			case config.QDiscTBF:
				log.Infof("Enabling TBF QDisc on %q rate=%d burst=%d", link.Name, link.TBFRate, link.TBFBurst)
				var err error
				qDisc, err = tbf.New(linkEP, n.Stack.Clock(), link.TBFRate, link.TBFBurst, 1000)
				if err != nil {
					return fmt.Errorf("creating TBF qdisc for %q: %w", link.Name, err)
				}
			}

			log.Infof("Enabling interface %q with id %d on addresses %+v (%v) w/ %d channels", link.Name, nicID, link.Addresses, mac, link.NumChannels)
			opts := stack.NICOptions{
				Name:                             link.Name,
				Multicast:                        link.Multicast,
				QDisc:                            qDisc,
				DeliverLinkPackets:               true,
				AllowExternalIPv4LoopbackTraffic: link.IsProxy && args.AllowExternalLoopbackTraffic,
			}
			if err := n.createNICWithAddrs(nicID, linkEP, opts, link.Addresses); err != nil {
				return err
			}

			// Collect the routes from this link.
			for _, r := range link.Routes {
				route, err := toTcpipRoute(&r, nicID)
				if err != nil {
					return err
				}
				routes = append(routes, route)
			}

			if !link.IsProxy {
				for _, neigh := range link.Neighbors {
					n.Stack.AddStaticNeighbor(nicID, networkProtocol(neigh.IP), neigh.IP, tcpip.LinkAddress(neigh.HardwareAddr))
				}
			}
		}
	} else if len(args.XDPLinks) > 0 {
		if nlinks := len(args.XDPLinks); nlinks > 1 {
			return fmt.Errorf("XDP only supports one link device, but got %d", nlinks)
		}
		link := args.XDPLinks[0]
		nicID := n.Stack.NextNICID()
		nicids[link.Name] = nicID

		// Get the AF_XDP socket.
		oldFD := args.FilePayload.Files[fdOffset].Fd()
		fd, err := unix.Dup(int(oldFD))
		if err != nil {
			return fmt.Errorf("failed to dup AF_XDP fd %v: %v", oldFD, err)
		}
		fdOffset++

		// When the sentry is responsible for binding, the runsc
		// process sends several other FDs in order to keep them open
		// and alive. These are for BPF programs and maps that, if
		// closed, will break the dispatcher.
		if link.Bind == sentryapi.BindSentry {
			for _, fdName := range []string{"program-fd", "sockmap-fd", "link-fd"} {
				oldFD := args.FilePayload.Files[fdOffset].Fd()
				if _, err := unix.Dup(int(oldFD)); err != nil {
					return fmt.Errorf("failed to dup %s with FD %d: %v", fdName, oldFD, err)
				}
				fdOffset++
			}
		}

		// Setup packet logging if requested.
		mac := tcpip.LinkAddress(link.LinkAddress)
		linkEP, err := xdp.New(&xdp.Options{
			FD:                fd,
			Address:           mac,
			TXChecksumOffload: link.TXChecksumOffload,
			RXChecksumOffload: link.RXChecksumOffload,
			InterfaceIndex:    link.InterfaceIndex,
			Bind:              link.Bind == sentryapi.BindSentry,
			GRO:               link.GVisorGRO,
		})
		if err != nil {
			return err
		}

		if args.PCAP {
			newFD, err := unix.Dup(int(args.FilePayload.Files[fdOffset].Fd()))
			if err != nil {
				return fmt.Errorf("failed to dup pcap FD: %v", err)
			}
			const packetTruncateSize = 4096
			linkEP, err = sniffer.NewWithWriter(linkEP, os.NewFile(uintptr(newFD), "pcap-file"), packetTruncateSize)
			if err != nil {
				return fmt.Errorf("failed to create PCAP logger: %v", err)
			}
			fdOffset++
		} else if args.LogPackets {
			linkEP = sniffer.New(linkEP)
		}

		var qDisc stack.QueueingDiscipline
		switch link.QDisc {
		case config.QDiscNone:
		case config.QDiscFIFO:
			log.Infof("Enabling FIFO QDisc on %q", link.Name)
			qDisc = fifo.New(linkEP, gomaxprocs.Base(), 1000)
		case config.QDiscTBF:
			log.Infof("Enabling TBF QDisc on %q rate=%d burst=%d", link.Name, link.TBFRate, link.TBFBurst)
			var err error
			qDisc, err = tbf.New(linkEP, n.Stack.Clock(), link.TBFRate, link.TBFBurst, 1000)
			if err != nil {
				return fmt.Errorf("creating TBF qdisc for %q: %w", link.Name, err)
			}
		}

		log.Infof("Enabling interface %q with id %d on addresses %+v (%v) w/ %d channels", link.Name, nicID, link.Addresses, mac, link.NumChannels)
		opts := stack.NICOptions{
			Name:               link.Name,
			Multicast:          link.Multicast,
			QDisc:              qDisc,
			DeliverLinkPackets: true,
		}
		if err := n.createNICWithAddrs(nicID, linkEP, opts, link.Addresses); err != nil {
			return err
		}

		// Collect the routes from this link.
		for _, r := range link.Routes {
			route, err := toTcpipRoute(&r, nicID)
			if err != nil {
				return err
			}
			routes = append(routes, route)
		}

		for _, neigh := range link.Neighbors {
			n.Stack.AddStaticNeighbor(nicID, networkProtocol(neigh.IP), neigh.IP, tcpip.LinkAddress(neigh.HardwareAddr))
		}
	}

	if !args.Defaultv4Gateway.Route.Empty() {
		nicID, ok := nicids[args.Defaultv4Gateway.Name]
		if !ok {
			return fmt.Errorf("invalid interface name %q for default route", args.Defaultv4Gateway.Name)
		}
		route, err := toTcpipRoute(&args.Defaultv4Gateway.Route, nicID)
		if err != nil {
			return err
		}
		routes = append(routes, route)
	}

	if !args.Defaultv6Gateway.Route.Empty() {
		nicID, ok := nicids[args.Defaultv6Gateway.Name]
		if !ok {
			return fmt.Errorf("invalid interface name %q for default route", args.Defaultv6Gateway.Name)
		}
		route, err := toTcpipRoute(&args.Defaultv6Gateway.Route, nicID)
		if err != nil {
			return err
		}
		routes = append(routes, route)
	}

	log.Infof("Setting routes %+v", routes)
	n.Stack.SetRouteTable(routes)

	// Set NAT table rules if necessary.
	if args.NATBlob {
		log.Infof("Replacing NAT table")
		iptReplaceBlob, err := io.ReadAll(args.FilePayload.Files[fdOffset])
		if err != nil {
			return fmt.Errorf("failed to read iptables blob: %v", err)
		}
		if err := netfilter.SetEntries(n.Kernel.RootUserNamespace(), n.Stack, iptReplaceBlob, false); err != nil {
			return fmt.Errorf("failed to SetEntries: %v", err)
		}
	}

	if args.PauseExternalNetworking {
		n.Stack.DisableAllNonLoopbackNICs()
	}

	n.Stack.SetAllowConnectedOnSave(args.AllowConnectedOnSave)

	return nil
}

// createNICWithAddrs creates a NIC in the network stack and adds the given
// addresses.
func (n *Network) createNICWithAddrs(id tcpip.NICID, ep stack.LinkEndpoint, opts stack.NICOptions, addrs []netip.Prefix) error {
	if err := n.Stack.CreateNICWithOptions(id, ep, opts); err != nil {
		return fmt.Errorf("CreateNICWithOptions(%d, _, %+v) failed: %v", id, opts, err)
	}

	for _, addr := range addrs {
		protocolAddr := tcpip.ProtocolAddress{
			Protocol:          networkProtocol(addr.Addr()),
			AddressWithPrefix: addr,
		}
		if err := n.Stack.AddProtocolAddress(id, protocolAddr, stack.AddressProperties{}); err != nil {
			return fmt.Errorf("AddProtocolAddress(%d, %+v, {}) failed: %s", id, protocolAddr, err)
		}
	}
	return nil
}

// networkProtocol returns the network protocol for addr.
func networkProtocol(addr netip.Addr) tcpip.NetworkProtocolNumber {
	if addr.Is4() {
		return ipv4.ProtocolNumber
	}
	return ipv6.ProtocolNumber
}

// --- Egress flow gate (Oca #447) ---------------------------------------------
//
// egressGateClient is the Sentry-side client of the Oca egress data path. Oca
// donates one AF_UNIX stream FD (--egress-fd); for every outbound TCP connect
// and every outbound UDP datagram the netstack calls CheckTCP/CheckUDP, which
// sends a compact flow descriptor over that FD and blocks for a one-byte verdict
// from the host Oca process (which runs the real Resolver — the single source of
// truth for policy, the DNS-derived allowlist, and the operator floor). No
// policy logic is duplicated here; this only marshals the flow tuple.
//
// FAIL-CLOSED is the contract: any framing/IO/timeout error denies the flow AND
// marks the connection dead, so no later flow is ever judged by a stale verdict
// (a reused conn could read flow N's late reply as flow N+1's verdict). The host
// call deadline includes waiting for other flows, so a slow host cannot create
// an unbounded queue under the callers' endpoint locks. The wire format mirrors
// github.com/0xCarbon/oca/network (gate.go) byte-for-byte; the leading version
// byte makes any drift fail closed instead of misparsing the tuple.
const (
	egressGateProtocolVersion = 1
	egressGateKindTCP         = 1
	egressGateKindUDP         = 2
	egressGateKindL7          = 3
	egressGateVerdictDeny     = 0
	egressGateVerdictAllow    = 1
	egressGateVerdictNeedMore = 2
	egressGateL7SniffLimit    = 32 * 1024
	egressGateCallTimeout     = 2 * time.Second
)

type egressGateClient struct {
	conn net.Conn
	// turn serializes request/reply pairs, while allowing callers to stop
	// waiting when their deadline expires or the client closes.
	turn      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// newEgressGateClient consumes fd, including on error.
func newEgressGateClient(fd int) (*egressGateClient, error) {
	f := os.NewFile(uintptr(fd), "egress-fd")
	if f == nil {
		return nil, fmt.Errorf("egress: invalid fd %d", fd)
	}
	return newEgressGateClientFile(f)
}

// newEgressGateClientFile consumes f, including on error. Keep the same file
// owner when the donated descriptor already has an os.File wrapper.
func newEgressGateClientFile(f *os.File) (*egressGateClient, error) {
	defer f.Close()
	conn, err := net.FileConn(f)
	if err != nil {
		return nil, fmt.Errorf("egress: FileConn: %w", err)
	}
	if _, ok := conn.(*net.UnixConn); !ok || conn.LocalAddr().Network() != "unix" || conn.RemoteAddr() == nil {
		conn.Close()
		return nil, fmt.Errorf("egress: FD must be a connected Unix stream socket")
	}
	return egressGateClientForConn(conn), nil
}

func egressGateClientForConn(conn net.Conn) *egressGateClient {
	return &egressGateClient{conn: conn, turn: make(chan struct{}, 1), done: make(chan struct{})}
}

// Close denies future egress checks and unblocks queued and active checks.
// It must not wait for the request/reply lock: the active request may be
// waiting for an unresponsive host. net.Conn permits Close concurrent with IO.
func (c *egressGateClient) Close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

// CheckTCP implements stack.EgressGate.
func (c *egressGateClient) CheckTCP(dst tcpip.FullAddress) tcpip.Error {
	verdict, err := c.check(egressGateKindTCP, dst, nil)
	if err != nil || verdict != egressGateVerdictAllow {
		return &tcpip.ErrConnectionRefused{}
	}
	return nil
}

// CheckUDP implements stack.EgressGate.
func (c *egressGateClient) CheckUDP(dst tcpip.FullAddress) tcpip.Error {
	verdict, err := c.check(egressGateKindUDP, dst, nil)
	if err != nil || verdict != egressGateVerdictAllow {
		return &tcpip.ErrConnectionRefused{}
	}
	return nil
}

// CheckL7 implements stack.EgressGate. prefix is the complete accumulated
// first-write prefix, not a delta, and is bounded by the TCP endpoint.
func (c *egressGateClient) CheckL7(dst tcpip.FullAddress, prefix []byte) (bool, tcpip.Error) {
	if len(prefix) > egressGateL7SniffLimit {
		return false, &tcpip.ErrConnectionRefused{}
	}
	verdict, err := c.check(egressGateKindL7, dst, prefix)
	if err != nil {
		return false, err
	}
	switch verdict {
	case egressGateVerdictAllow:
		return false, nil
	case egressGateVerdictNeedMore:
		return true, nil
	default:
		return false, &tcpip.ErrConnectionRefused{}
	}
}

func (c *egressGateClient) check(kind byte, dst tcpip.FullAddress, prefix []byte) (byte, tcpip.Error) {
	deadline := time.Now().Add(egressGateCallTimeout)
	if !dst.Addr.IsValid() {
		return 0, &tcpip.ErrConnectionRefused{}
	}
	// Intra-sandbox loopback (and the unspecified address) never leave the
	// netstack, so they are not egress and must not be gated — the guest's own
	// 127.0.0.1/::1 services must keep working. Routed link-local/metadata
	// destinations are NOT loopback and stay gated by the host operator floor.
	if egressGateIsLoopbackOrUnspecified(dst.Addr) {
		return egressGateVerdictAllow, nil
	}
	return c.checkUntil(kind, dst, prefix, deadline)
}

// checkUntil includes queueing in the deadline. Expiry before sending a request
// denies just that flow; any failure once IO starts closes the shared stream.
func (c *egressGateClient) checkUntil(kind byte, dst tcpip.FullAddress, prefix []byte, deadline time.Time) (byte, tcpip.Error) {
	select {
	case c.turn <- struct{}{}:
	default:
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case c.turn <- struct{}{}:
		case <-c.done:
			return 0, &tcpip.ErrConnectionRefused{}
		case <-timer.C:
			return 0, &tcpip.ErrConnectionRefused{}
		}
	}
	defer func() { <-c.turn }()
	select {
	case <-c.done:
		return 0, &tcpip.ErrConnectionRefused{}
	default:
	}
	// Acquiring turn and expiring can happen together; do not send a request
	// whose reply cannot be received within the caller's original budget.
	if !time.Now().Before(deadline) {
		return 0, &tcpip.ErrConnectionRefused{}
	}
	// body: version(1) kind(1) ip(16, v4 as v4-in-v6) port(2)
	frame := make([]byte, 24+len(prefix))
	body := frame[4:]
	body[0] = egressGateProtocolVersion
	body[1] = kind
	ip16 := egressGateAddr16(dst.Addr)
	copy(body[2:18], ip16[:])
	binary.BigEndian.PutUint16(body[18:20], dst.Port)
	copy(body[20:], prefix)
	binary.BigEndian.PutUint32(frame[0:4], uint32(len(body)))

	if err := c.conn.SetDeadline(deadline); err != nil {
		c.Close()
		return 0, &tcpip.ErrConnectionRefused{}
	}
	if n, err := c.conn.Write(frame); err != nil || n != len(frame) {
		c.Close()
		return 0, &tcpip.ErrConnectionRefused{}
	}
	var v [1]byte
	if _, err := io.ReadFull(c.conn, v[:]); err != nil {
		c.Close()
		return 0, &tcpip.ErrConnectionRefused{}
	}
	switch v[0] {
	case egressGateVerdictDeny, egressGateVerdictAllow:
		return v[0], nil
	case egressGateVerdictNeedMore:
		if kind == egressGateKindL7 {
			return v[0], nil
		}
	}
	// Unknown verdicts and need-more on TCP/UDP indicate a protocol mismatch.
	// Never risk applying later bytes from this stream to a different flow.
	c.Close()
	return 0, &tcpip.ErrConnectionRefused{}
}

// egressGateIsLoopbackOrUnspecified reports whether a is a loopback (127/8,
// ::1) or the unspecified address — traffic that never egresses.
func egressGateIsLoopbackOrUnspecified(a tcpip.Address) bool {
	a = a.Unmap()
	return a.IsValid() && (a.IsLoopback() || a.IsUnspecified())
}

// egressGateAddr16 renders a tcpip.Address as the 16-byte form the host gate
// decodes (netip.AddrFrom16().Unmap()), encoding IPv4 as v4-in-v6.
func egressGateAddr16(a tcpip.Address) [16]byte {
	return a.As16()
}
