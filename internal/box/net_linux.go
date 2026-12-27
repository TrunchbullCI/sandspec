package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/TrunchbullCI/sandspec/backend"
)

// hostEntry is one reachable destination and the address that stands for it
// inside the sandbox.
type hostEntry struct {
	Endpoint backend.Endpoint
	IP       string
	Name     string // for /etc/hosts; empty when the host is an address
}

func hostEntries(endpoints []backend.Endpoint) ([]hostEntry, error) {
	var entries []hostEntry
	ips := map[string]string{}
	for _, e := range endpoints {
		h := hostEntry{Endpoint: e}
		if addr, err := netip.ParseAddr(e.Host); err == nil {
			if !addr.Is4() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() {
				return nil, fmt.Errorf("cannot connect to address %s: only ordinary IPv4 addresses and names are supported", e.Host)
			}
			h.IP = e.Host
		} else {
			if ips[e.Host] == "" {
				if len(ips) == 250 {
					return nil, errors.New("too many Connect hosts")
				}
				ips[e.Host] = fmt.Sprintf("127.77.0.%d", len(ips)+1)
			}
			h.IP, h.Name = ips[e.Host], e.Host
		}
		entries = append(entries, h)
	}
	return entries, nil
}

// loopback brings up the only interface and gives it the declared addresses.
func loopback(hosts []hostEntry) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	lo, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	lo.SetUint16(unix.IFF_UP | unix.IFF_RUNNING)
	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, lo); err != nil {
		return fmt.Errorf("bring up loopback: %w", err)
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		if h.Name != "" || seen[h.IP] {
			continue
		}
		seen[h.IP] = true
		label := "lo:" + strconv.Itoa(len(seen))
		set := func(request uint, ip net.IP) error {
			r, err := unix.NewIfreq(label)
			if err == nil {
				err = r.SetInet4Addr(ip.To4())
			}
			if err == nil {
				err = unix.IoctlIfreq(fd, request, r)
			}
			return err
		}
		if err := errors.Join(
			set(unix.SIOCSIFADDR, net.ParseIP(h.IP)),
			set(unix.SIOCSIFNETMASK, net.IPv4bcast),
		); err != nil {
			return fmt.Errorf("add address %s: %w", h.IP, err)
		}
	}
	return nil
}

// inNamespace runs f on a thread that is in another network namespace. A
// socket stays in the namespace it was created in.
func inNamespace(ns *os.File, f func() error) error {
	result := make(chan error, 1)
	go func() {
		// Never unlocked, so the runtime discards the thread.
		runtime.LockOSThread()
		if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
			result <- err
			return
		}
		result <- f()
	}()
	return <-result
}

func (b *box) interfaceFlags(name string) (flags uint16, err error) {
	err = inNamespace(b.netns, func() error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		r, err := unix.NewIfreq(name)
		if err != nil {
			return err
		}
		if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, r); err != nil {
			return err
		}
		flags = r.Uint16()
		return nil
	})
	return flags, err
}

// forward listens inside the sandbox and connects each connection to its one
// destination from outside.
func (b *box) forward(h hostEntry) (net.Listener, error) {
	var l net.Listener
	err := inNamespace(b.netns, func() (err error) {
		l, err = net.Listen("tcp4", net.JoinHostPort(h.IP, strconv.Itoa(h.Endpoint.Port)))
		return err
	})
	if err != nil {
		return nil, err
	}
	go func() {
		slots := make(chan struct{}, 128)
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			slots <- struct{}{}
			go func() {
				defer func() { <-slots }()
				defer conn.Close()
				target, err := b.dial(h.Endpoint)
				if err != nil {
					return
				}
				defer target.Close()
				relayConn(conn, target)
			}()
		}
	}()
	return l, nil
}

func relayConn(a, b net.Conn) {
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		io.Copy(dst, src)
		if c, ok := dst.(*net.TCPConn); ok {
			c.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-done
	<-done
}

func (b *box) dial(e backend.Endpoint) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()
	if e.Process {
		return b.dialPeer(ctx, e)
	}
	d := net.Dialer{}
	if _, err := netip.ParseAddr(e.Host); err == nil {
		return d.DialContext(ctx, "tcp4", net.JoinHostPort(e.Host, strconv.Itoa(e.Port)))
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", e.Host)
	if err != nil {
		return nil, err
	}
	err = fmt.Errorf("%s has no public address", e.Host)
	for _, addr := range addrs {
		if !public(addr.Unmap()) {
			continue
		}
		var c net.Conn
		if c, err = d.DialContext(ctx, "tcp", netip.AddrPortFrom(addr.Unmap(), uint16(e.Port)).String()); err == nil {
			return c, nil
		}
	}
	return nil, err
}

var sharedRange = netip.MustParsePrefix("100.64.0.0/10")

// public reports whether a name may lead to an address. Names must not lead
// into the machine's own network, where cloud metadata services live; a
// declaration can still name a private IPv4 address directly.
func public(a netip.Addr) bool {
	return a.IsGlobalUnicast() && !a.IsPrivate() && !sharedRange.Contains(a)
}

// dialPeer connects to another sandbox, waiting for it to listen.
func (b *box) dialPeer(ctx context.Context, e backend.Endpoint) (net.Conn, error) {
	for {
		peer := b.server.peer(e.Host)
		if peer == nil {
			return nil, fmt.Errorf("process %q is not running", e.Host)
		}
		var c net.Conn
		err := inNamespace(peer.netns, func() (err error) {
			d := net.Dialer{Timeout: 5 * time.Second}
			c, err = d.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(e.Port)))
			return err
		})
		if err == nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(50 * time.Millisecond):
		}
	}
}
