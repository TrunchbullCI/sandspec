package box

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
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

	"github.com/TrunchbullCI/sandspec/internal/proxy"
	"github.com/TrunchbullCI/sandspec/internal/wire"
)

const (
	linkMTU = 1500
	nic     = 1
	// Names get addresses from the range reserved for benchmarks, which is
	// never routed on the internet.
	standInBase = 198<<24 | 18<<16
	standInSize = 1 << 17
	udpIdle     = time.Minute
	dialTimeout = 15 * time.Second
)

// gateway is the other end of the sandbox's only network link. It decides
// about every connection in user space.
type gateway struct {
	stack *stack.Stack
	link  *channel.Endpoint
	tun   *os.File
	rules atomic.Pointer[wire.Network]
	log   *feed
	ctx   context.Context
	stop  context.CancelFunc
	work  sync.WaitGroup

	mu    sync.Mutex
	names []string // the stand-in address of names[i] is standInBase+1+i
	live  map[io.Closer]target
	seen  map[string]time.Time
}

// target is where a connection wants to go.
type target struct {
	protocol string
	addr     netip.Addr
	port     int
	name     string
}

func newGateway(ns *os.File, p *wire.Plan, proxies []*proxy.Proxy, log *feed) (*gateway, error) {
	g := &gateway{log: log, live: map[io.Closer]target{}, seen: map[string]time.Time{}}
	g.ctx, g.stop = context.WithCancel(context.Background())
	rules := p.Network
	g.rules.Store(&rules)
	err := inNamespace(ns, func() (err error) {
		g.tun, err = openTUN("eth0")
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("network device: %w", err)
	}
	if err := configureLink(ns); err != nil {
		g.tun.Close()
		return nil, fmt.Errorf("network device: %w", err)
	}
	g.link = channel.New(4096, linkMTU, "")
	g.stack = stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	check := func(what string, err tcpip.Error) error {
		if err != nil {
			return fmt.Errorf("%s: %s", what, err)
		}
		return nil
	}
	address := func(s string, bits int) tcpip.ProtocolAddress {
		proto := ipv4.ProtocolNumber
		if bits > 32 {
			proto = ipv6.ProtocolNumber
		}
		return tcpip.ProtocolAddress{Protocol: proto, AddressWithPrefix: netip.PrefixFrom(netip.MustParseAddr(s), bits)}
	}
	sack := tcpip.TCPSACKEnabled(true)
	if err := errors.Join(
		check("network stack", g.stack.CreateNIC(nic, g.link)),
		check("network stack", g.stack.AddProtocolAddress(nic, address(wire.Gateway, 32), stack.AddressProperties{})),
		check("network stack", g.stack.AddProtocolAddress(nic, address(wire.Gateway6, 128), stack.AddressProperties{})),
		check("network stack", g.stack.SetPromiscuousMode(nic, true)),
		check("network stack", g.stack.SetSpoofing(nic, true)),
		check("network stack", g.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sack)),
	); err != nil {
		g.tun.Close()
		return nil, err
	}
	g.stack.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: nic}, {Destination: header.IPv6EmptySubnet, NIC: nic},
	})
	g.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, tcp.NewForwarder(g.stack, 0, 1024, g.tcp).HandlePacket)
	g.stack.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(g.stack, g.udp).HandlePacket)

	dns, err := gonet.DialUDP(g.stack, g.address(53), nil, ipv4.ProtocolNumber)
	if err != nil {
		g.close()
		return nil, err
	}
	g.work.Go(func() { g.serveDNS(dns) })
	for _, px := range proxies {
		l, err := gonet.ListenTCP(g.stack, *g.address(px.Port), ipv4.ProtocolNumber)
		if err != nil {
			g.close()
			return nil, err
		}
		server := &http.Server{Handler: px}
		context.AfterFunc(g.ctx, func() { server.Close() })
		go server.Serve(l)
	}
	in, out := newShaper(g), newShaper(g)
	g.work.Go(func() { g.fromSandbox(in) })
	g.work.Go(func() { g.toSandbox(out) })
	go in.run(g.inject)
	go out.run(func(packet []byte) { _, _ = g.tun.Write(packet) })
	return g, nil
}

func (g *gateway) address(port int) *tcpip.FullAddress {
	return &tcpip.FullAddress{NIC: nic, Addr: tcpip.AddrFromSlice(netip.MustParseAddr(wire.Gateway).AsSlice()), Port: uint16(port)}
}

func openTUN(name string) (*os.File, error) {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	r, err := unix.NewIfreq(name)
	if err == nil {
		r.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
		err = unix.IoctlIfreq(fd, unix.TUNSETIFF, r)
	}
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "tun"), nil
}

func configureLink(ns *os.File) error {
	h, err := netlink.NewHandleAt(netns.NsHandle(ns.Fd()))
	if err != nil {
		return err
	}
	defer h.Close()
	lo, err := h.LinkByName("lo")
	if err != nil {
		return err
	}
	if err := h.LinkSetUp(lo); err != nil {
		return err
	}
	eth, err := h.LinkByName("eth0")
	if err != nil {
		return err
	}
	// Without IPv6 in the kernel there is nothing to route or refuse.
	_, err = os.Stat("/proc/net/if_inet6")
	six := err == nil
	for _, a := range []string{wire.Address + "/24", wire.Address6 + "/64"} {
		addr, err := netlink.ParseAddr(a)
		if err != nil {
			return err
		}
		if addr.IP.To4() == nil {
			if !six {
				continue
			}
			addr.Flags = unix.IFA_F_NODAD
		}
		if err := h.AddrAdd(eth, addr); err != nil {
			return fmt.Errorf("address %s: %w", a, err)
		}
	}
	if err := h.LinkSetUp(eth); err != nil {
		return err
	}
	for _, all := range []string{"0.0.0.0/0", "::/0"} {
		_, dst, _ := net.ParseCIDR(all)
		if dst.IP.To4() == nil && !six {
			continue
		}
		if err := h.RouteAdd(&netlink.Route{LinkIndex: eth.Attrs().Index, Dst: dst}); err != nil {
			return fmt.Errorf("default route: %w", err)
		}
	}
	return nil
}

// fromSandbox reads packets the sandbox sends. TCP and UDP go to the stack,
// which asks for a decision. Everything else ends here.
func (g *gateway) fromSandbox(s *shaper) {
	buf := make([]byte, 65536)
	for {
		n, err := g.tun.Read(buf)
		if err != nil {
			g.stop()
			return
		}
		packet := slices.Clone(buf[:n])
		protocol, dst, ok := parse(packet)
		if !ok {
			continue
		}
		if protocol == unix.IPPROTO_TCP || protocol == unix.IPPROTO_UDP {
			s.push(packet)
			continue
		}
		// The kernel's own IPv6 housekeeping is not a connection attempt.
		if dst.IsMulticast() || dst.IsLinkLocalUnicast() && dst.Is6() {
			continue
		}
		g.logOnce(wire.Connection{Protocol: protocolName(protocol), Address: dst.String(), Name: g.nameOf(dst), Reason: "only TCP and UDP can be allowed"})
	}
}

// parse reads the protocol and destination of a packet.
func parse(p []byte) (protocol int, dst netip.Addr, ok bool) {
	switch {
	case len(p) >= 20 && p[0]>>4 == 4:
		dst, _ = netip.AddrFromSlice(p[16:20])
		return int(p[9]), dst, true
	case len(p) >= 40 && p[0]>>4 == 6:
		dst, _ = netip.AddrFromSlice(p[24:40])
		protocol, rest := int(p[6]), p[40:]
		for (protocol == 0 || protocol == 43 || protocol == 44 || protocol == 60) && len(rest) >= 8 {
			size := 8
			if protocol != 44 {
				size += int(rest[1]) * 8
			}
			if len(rest) < size {
				break
			}
			protocol, rest = int(rest[0]), rest[size:]
		}
		return protocol, dst, true
	}
	return 0, dst, false
}

func protocolName(n int) string {
	switch n {
	case unix.IPPROTO_ICMP, unix.IPPROTO_ICMPV6:
		return "icmp"
	case unix.IPPROTO_SCTP:
		return "sctp"
	}
	return "ip-" + strconv.Itoa(n)
}

func (g *gateway) inject(packet []byte) {
	proto := header.IPv4ProtocolNumber
	if packet[0]>>4 == 6 {
		proto = header.IPv6ProtocolNumber
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
	g.link.InjectInbound(proto, pkt)
	pkt.DecRef()
}

func (g *gateway) toSandbox(s *shaper) {
	for {
		pkt := g.link.ReadContext(g.ctx)
		if pkt == nil {
			return
		}
		s.push(pkt.ToView().AsSlice())
		pkt.DecRef()
	}
}

var awsMetadata6 = netip.MustParseAddr("fd00:ec2::254")

// decide looks a destination up in the current rules.
func (g *gateway) decide(t target) (allowed bool, reason string) {
	rules := g.rules.Load()
	if g.isStandIn(t.addr) && t.name == "" {
		return false, "this address stands for no name"
	}
	// Cloud providers answer VMs there, with secrets of the VM.
	if a := t.addr.Unmap(); a.IsLinkLocalUnicast() || a == awsMetadata6 {
		return false, "link-local and metadata addresses are always refused"
	}
	for _, d := range rules.Allow {
		if d.UDP != (t.protocol == "udp") || len(d.Ports) > 0 && !slices.Contains(d.Ports, t.port) {
			continue
		}
		if t.name != "" {
			if d.Domain != "" && matches(d.Domain, t.name) {
				return true, ""
			}
			continue
		}
		if d.Address != "" {
			if p, err := netip.ParsePrefix(d.Address); err == nil && p.Contains(t.addr) {
				return true, ""
			}
		}
	}
	return false, "not in Network.Allow"
}

func matches(pattern, name string) bool {
	if rest, ok := strings.CutPrefix(pattern, "*"); ok {
		return strings.HasSuffix(name, rest) && len(name) > len(rest)
	}
	return pattern == name
}

func (g *gateway) isStandIn(a netip.Addr) bool {
	if !a.Is4() {
		return false
	}
	b := a.As4()
	n := binary.BigEndian.Uint32(b[:])
	return n >= standInBase && n < standInBase+standInSize
}

func (g *gateway) nameOf(a netip.Addr) string {
	if !g.isStandIn(a) {
		return ""
	}
	b := a.As4()
	i := int(binary.BigEndian.Uint32(b[:])) - standInBase - 1
	g.mu.Lock()
	defer g.mu.Unlock()
	if i < 0 || i >= len(g.names) {
		return ""
	}
	return g.names[i]
}

func (g *gateway) standIn(name string) (a [4]byte, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := slices.Index(g.names, name)
	if i < 0 {
		if len(g.names) >= 4096 {
			return a, false // only reachable with a wildcard rule
		}
		i = len(g.names)
		g.names = append(g.names, name)
	}
	binary.BigEndian.PutUint32(a[:], uint32(standInBase+1+i))
	return a, true
}

func (g *gateway) targetOf(protocol string, id stack.TransportEndpointID) target {
	addr := id.Local.Addr()
	return target{protocol: protocol, addr: addr, port: int(id.Local.Port()), name: g.nameOf(addr)}
}

func (g *gateway) record(t target, allowed bool, reason string) {
	g.log.add(wire.Connection{
		Time: time.Now(), Protocol: t.protocol, Address: t.addr.String(), Port: t.port, Name: t.name, Allowed: allowed, Reason: reason,
	})
}

// logOnce logs a kind of packet at most once a second for each destination.
func (g *gateway) logOnce(c wire.Connection) {
	c.Time = time.Now()
	key := c.Protocol + " " + c.Address
	g.mu.Lock()
	recent := c.Time.Sub(g.seen[key]) < time.Second
	if !recent {
		if len(g.seen) > 4096 {
			clear(g.seen)
		}
		g.seen[key] = c.Time
	}
	g.mu.Unlock()
	if !recent {
		g.log.add(c)
	}
}

func (g *gateway) tcp(r *tcp.ForwarderRequest) {
	t := g.targetOf("tcp", r.ID())
	allowed, reason := g.decide(t)
	if !allowed {
		g.record(t, false, reason)
		r.Complete(true)
		return
	}
	upstream, err := g.dial(t)
	if err != nil {
		g.record(t, true, "failed: "+err.Error())
		r.Complete(true)
		return
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		upstream.Close()
		r.Complete(true)
		return
	}
	r.Complete(false)
	conn := gonet.NewTCPConn(&wq, ep)
	g.record(t, true, "")
	g.relay(t, conn, upstream)
}

// relay joins two connections until both directions end or the rules change.
func (g *gateway) relay(t target, conn *gonet.TCPConn, upstream net.Conn) {
	defer conn.Close()
	defer upstream.Close()
	if !g.track(upstream, t) {
		return
	}
	defer g.untrack(upstream)
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(upstream, conn)
		if c, ok := upstream.(*net.TCPConn); ok {
			c.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		io.Copy(conn, upstream)
		conn.CloseWrite()
		done <- struct{}{}
	}()
	<-done
	<-done
}

// track remembers a connection so that new rules can end it.
func (g *gateway) track(c io.Closer, t target) bool {
	g.mu.Lock()
	g.live[c] = t
	g.mu.Unlock()
	allowed, _ := g.decide(t)
	if !allowed || g.ctx.Err() != nil {
		g.untrack(c)
		return false
	}
	return true
}

func (g *gateway) untrack(c io.Closer) {
	g.mu.Lock()
	delete(g.live, c)
	g.mu.Unlock()
}

func (g *gateway) dial(t target) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(g.ctx, dialTimeout)
	defer cancel()
	d := net.Dialer{}
	port := strconv.Itoa(t.port)
	if t.name == "" {
		return d.DialContext(ctx, t.protocol, net.JoinHostPort(t.addr.String(), port))
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", t.name)
	if err != nil {
		return nil, err
	}
	err = fmt.Errorf("%s has no public address", t.name)
	for _, a := range addrs {
		if a = a.Unmap(); !public(a) {
			continue
		}
		var c net.Conn
		if c, err = d.DialContext(ctx, t.protocol, net.JoinHostPort(a.String(), port)); err == nil {
			return c, nil
		}
	}
	return nil, err
}

func (g *gateway) udp(r *udp.ForwarderRequest) bool {
	t := g.targetOf("udp", r.ID())
	allowed, reason := g.decide(t)
	if !allowed {
		g.logOnce(wire.Connection{Protocol: "udp", Address: t.addr.String(), Port: t.port, Name: t.name, Reason: reason})
		return false
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		return true
	}
	conn := gonet.NewUDPConn(&wq, ep)
	g.record(t, true, "")
	go func() {
		defer conn.Close()
		upstream, err := g.dial(t)
		if err != nil {
			return
		}
		defer upstream.Close()
		if !g.track(upstream, t) {
			return
		}
		defer g.untrack(upstream)
		pipe := func(dst, src net.Conn) {
			buf := make([]byte, 65536)
			for {
				_ = src.SetReadDeadline(time.Now().Add(udpIdle))
				n, err := src.Read(buf)
				if err != nil {
					return
				}
				if _, err := dst.Write(buf[:n]); err != nil {
					return
				}
			}
		}
		done := make(chan struct{}, 2)
		go func() { pipe(upstream, conn); done <- struct{}{} }()
		go func() { pipe(conn, upstream); done <- struct{}{} }()
		<-done
	}()
	return true
}

// serveDNS answers for allowed names with stand-in addresses. No question
// leaves the machine.
func (g *gateway) serveDNS(conn *gonet.UDPConn) {
	context.AfterFunc(g.ctx, func() { conn.Close() })
	buf := make([]byte, 4096)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if answer := g.answer(buf[:n]); answer != nil {
			_, _ = conn.WriteTo(answer, from)
		}
	}
}

func (g *gateway) answer(question []byte) []byte {
	var m dnsmessage.Message
	var parser dnsmessage.Parser
	h, err := parser.Start(question)
	if err != nil || h.Response {
		return nil
	}
	q, err := parser.Question()
	if err != nil {
		return nil
	}
	name := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
	allowed := slices.ContainsFunc(g.rules.Load().Allow, func(d wire.Destination) bool {
		return d.Domain != "" && matches(d.Domain, name)
	})
	m.Header = dnsmessage.Header{ID: h.ID, Response: true, Authoritative: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	m.Questions = []dnsmessage.Question{q}
	reason := ""
	switch {
	case !allowed:
		m.RCode, reason = dnsmessage.RCodeNameError, "not in Network.Allow"
	case q.Type == dnsmessage.TypeA:
		if a, ok := g.standIn(name); ok {
			m.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: 5},
				Body:   &dnsmessage.AResource{A: a},
			}}
		}
	}
	g.logOnce(wire.Connection{Protocol: "dns", Address: name, Name: name, Allowed: allowed, Reason: reason})
	data, err := m.Pack()
	if err != nil {
		return nil
	}
	return data
}

// setRules replaces the rules and ends connections they no longer allow.
func (g *gateway) setRules(n wire.Network) {
	g.rules.Store(&n)
	g.mu.Lock()
	open := make(map[io.Closer]target, len(g.live))
	for c, t := range g.live {
		open[c] = t
	}
	g.mu.Unlock()
	for c, t := range open {
		if allowed, _ := g.decide(t); !allowed {
			c.Close()
		}
	}
}

// connect opens a connection to a port of the sandbox from outside.
func (g *gateway) connect(ctx context.Context, port int) (net.Conn, error) {
	if !slices.Contains(g.rules.Load().Open, port) {
		return nil, fmt.Errorf("port %d is not in Network.Open", port)
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	to := tcpip.FullAddress{NIC: nic, Addr: tcpip.AddrFromSlice(netip.MustParseAddr(wire.Address).AsSlice()), Port: uint16(port)}
	return gonet.DialTCPWithBind(ctx, g.stack, *g.address(0), to, ipv4.ProtocolNumber)
}

func (g *gateway) close() {
	g.stop()
	g.mu.Lock()
	for c := range g.live {
		c.Close()
	}
	g.mu.Unlock()
	g.tun.Close()
	g.link.Close()
	g.work.Wait()
	g.stack.Destroy()
}

// shaper adds latency, loss and a speed limit to one direction.
type shaper struct {
	g     *gateway
	queue chan delayed
	free  time.Time // when the link has sent everything so far
}

type delayed struct {
	at     time.Time
	packet []byte
}

func newShaper(g *gateway) *shaper { return &shaper{g: g, queue: make(chan delayed, 4096)} }

func (s *shaper) push(packet []byte) {
	r := s.g.rules.Load()
	if r.Loss > 0 && rand.Float64() < r.Loss {
		return
	}
	now := time.Now()
	at := now
	if r.Bandwidth > 0 {
		if s.free.Before(now) {
			s.free = now
		}
		// A real link drops what waits too long.
		if s.free.Sub(now) > 200*time.Millisecond && len(s.queue) > 16 {
			return
		}
		s.free = s.free.Add(time.Duration(float64(len(packet)*8) / float64(r.Bandwidth) * float64(time.Second)))
		at = s.free
	}
	select {
	case s.queue <- delayed{at.Add(r.Latency), slices.Clone(packet)}:
	default:
	}
}

func (s *shaper) run(send func([]byte)) {
	runtime.LockOSThread() // for steadier timing
	defer runtime.UnlockOSThread()
	for {
		select {
		case <-s.g.ctx.Done():
			return
		case d := <-s.queue:
			if wait := time.Until(d.at); wait > 0 {
				select {
				case <-s.g.ctx.Done():
					return
				case <-time.After(wait):
				}
			}
			send(d.packet)
		}
	}
}
