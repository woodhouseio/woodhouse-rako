package rako

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ConnConfig configures a Conn.
type ConnConfig struct {
	// Port is the local UDP port. It is used literally: 0 picks an ephemeral
	// port (tests). Bridges reply to the source port and broadcast status
	// frames to DefaultPort, so production use wants DefaultPort.
	Port int
	// DedupWindow merges identical status frames from different sources
	// (default 2s).
	DedupWindow time.Duration
	// StatusBuffer is the capacity of the status channel (default 256).
	StatusBuffer int
	// SourceKey names the sender of a datagram for duplicate merging. The
	// default is the IP address only (bridges may vary their source port).
	SourceKey func(*net.UDPAddr) string
}

// DefaultConnConfig listens on DefaultPort.
func DefaultConnConfig() ConnConfig { return ConnConfig{Port: DefaultPort} }

// StatusEvent is a status frame received from the network.
type StatusEvent struct {
	Src   *net.UDPAddr
	Frame StatusFrame
	Raw   []byte
	At    time.Time
}

// Device is a discovery reply.
type Device struct {
	IP     net.IP
	Name   string
	MAC    string
	Hub    bool // reply carried the HUB marker
	APIVer string
}

// Conn owns one UDP socket shared by discovery, status listening and all
// Clients.
type Conn struct {
	sock    *net.UDPConn
	srcKey  func(*net.UDPAddr) string
	status  chan StatusEvent
	dropped atomic.Int64

	mu        sync.Mutex
	dedup     *Dedup
	replies   map[string]chan string // bridge IP -> AOK/AERROR replies
	caches    map[string]chan []byte // bridge IP -> C/X datagrams
	discovery chan Device

	closeOnce sync.Once
	closed    chan struct{}
	done      chan struct{}
}

// ListenConn opens the socket and starts the read loop.
func ListenConn(cfg ConnConfig) (*Conn, error) {
	if cfg.DedupWindow == 0 {
		cfg.DedupWindow = 2 * time.Second
	}
	if cfg.StatusBuffer == 0 {
		cfg.StatusBuffer = 256
	}
	if cfg.SourceKey == nil {
		cfg.SourceKey = func(a *net.UDPAddr) string { return a.IP.String() }
	}
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{Port: cfg.Port})
	if err != nil {
		return nil, err
	}
	c := &Conn{
		sock:    sock,
		srcKey:  cfg.SourceKey,
		status:  make(chan StatusEvent, cfg.StatusBuffer),
		dedup:   NewDedup(cfg.DedupWindow),
		replies: map[string]chan string{},
		caches:  map[string]chan []byte{},
		closed:  make(chan struct{}),
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Addr is the local socket address.
func (c *Conn) Addr() *net.UDPAddr { return c.sock.LocalAddr().(*net.UDPAddr) }

// Status delivers merged status frames. It is closed by Close. When the
// consumer falls behind, new frames are dropped (see Dropped).
func (c *Conn) Status() <-chan StatusEvent { return c.status }

// Dropped counts status frames discarded because the channel was full.
func (c *Conn) Dropped() int64 { return c.dropped.Load() }

// Close shuts the socket and the status channel.
func (c *Conn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closed)
		err = c.sock.Close()
	})
	<-c.done
	return err
}

func (c *Conn) readLoop() {
	defer close(c.done)
	defer close(c.status)
	buf := make([]byte, 65535)
	for {
		n, addr, err := c.sock.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-c.closed:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		c.handle(append([]byte(nil), buf[:n]...), addr)
	}
}

func (c *Conn) handle(pkt []byte, addr *net.UDPAddr) {
	ip := addr.IP.String()
	switch {
	case len(pkt) == 0:
	case pkt[0] == 'D' && len(pkt) <= 3:
		// Discovery request: our own broadcast looped back, or another client.
	case bytes.HasPrefix(pkt, []byte("AOK")) || bytes.HasPrefix(pkt, []byte("AERROR")):
		c.mu.Lock()
		ch := c.replies[ip]
		c.mu.Unlock()
		if ch != nil {
			select {
			case ch <- strings.TrimSpace(string(pkt)):
			default:
			}
		}
	case pkt[0] == 'S' && len(pkt) >= 7 && int(pkt[1]) == len(pkt)-2:
		f, err := ParseStatus(pkt)
		if err != nil {
			return
		}
		now := time.Now()
		c.mu.Lock()
		dup, _ := c.dedup.IsDup(now, c.srcKey(addr), pkt)
		c.mu.Unlock()
		if dup {
			return
		}
		select {
		case c.status <- StatusEvent{Src: addr, Frame: f, Raw: pkt, At: now}:
		default:
			c.dropped.Add(1)
		}
	case (pkt[0] == 'C' || pkt[0] == 'X') && c.routeCache(ip, pkt):
	default:
		c.mu.Lock()
		d := c.discovery
		c.mu.Unlock()
		if d == nil {
			return
		}
		if dev, ok := parseDiscovery(pkt, addr.IP); ok {
			select {
			case d <- dev:
			default:
			}
		}
	}
}

func (c *Conn) routeCache(ip string, pkt []byte) bool {
	c.mu.Lock()
	ch := c.caches[ip]
	c.mu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- pkt:
	default:
	}
	return true
}

// parseDiscovery decodes "NAME\r\nMAC\r\n[HUB\r\nAPIVER\r\n]".
func parseDiscovery(pkt []byte, ip net.IP) (Device, bool) {
	lines := strings.Split(strings.TrimRight(string(pkt), "\r\n"), "\r\n")
	if len(lines) < 2 || strings.TrimSpace(lines[0]) == "" || strings.TrimSpace(lines[1]) == "" {
		return Device{}, false
	}
	d := Device{IP: ip, Name: strings.TrimSpace(lines[0]), MAC: strings.TrimSpace(lines[1])}
	if len(lines) >= 3 {
		d.Hub = strings.TrimSpace(lines[2]) == "HUB"
	}
	if len(lines) >= 4 {
		d.APIVer = strings.TrimSpace(lines[3])
	}
	return d, true
}

// BroadcastAddr is the default discovery destination.
func BroadcastAddr() *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4bcast, Port: DefaultPort}
}

// Discover sends "DXH" to dst (BroadcastAddr in production, a unicast address
// in tests) and collects replies for wait or until ctx ends. One reply per
// source IP is kept. Only one Discover may run at a time.
func (c *Conn) Discover(ctx context.Context, dst *net.UDPAddr, wait time.Duration) ([]Device, error) {
	ch := make(chan Device, 64)
	c.mu.Lock()
	if c.discovery != nil {
		c.mu.Unlock()
		return nil, errors.New("rako: discovery already running")
	}
	c.discovery = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.discovery = nil
		c.mu.Unlock()
	}()

	if _, err := c.sock.WriteToUDP([]byte("DXH"), dst); err != nil {
		return nil, err
	}
	var out []Device
	seen := map[string]bool{}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case d := <-ch:
			if k := d.IP.String(); !seen[k] {
				seen[k] = true
				out = append(out, d)
			}
		case <-timer.C:
			return out, nil
		case <-ctx.Done():
			return out, ctx.Err()
		case <-c.closed:
			return out, net.ErrClosed
		}
	}
}

// awaitReply registers for AOK/AERROR replies from ip. The returned release
// func must be called.
func (c *Conn) awaitReply(ip string) (<-chan string, func()) {
	ch := make(chan string, 8)
	c.mu.Lock()
	c.replies[ip] = ch
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		if c.replies[ip] == ch {
			delete(c.replies, ip)
		}
		c.mu.Unlock()
	}
}

// awaitCache registers for C/X datagrams from ip.
func (c *Conn) awaitCache(ip string) (<-chan []byte, func()) {
	ch := make(chan []byte, 64)
	c.mu.Lock()
	c.caches[ip] = ch
	c.mu.Unlock()
	return ch, func() {
		c.mu.Lock()
		if c.caches[ip] == ch {
			delete(c.caches, ip)
		}
		c.mu.Unlock()
	}
}

func (c *Conn) writeTo(b []byte, dst *net.UDPAddr) error {
	if _, err := c.sock.WriteToUDP(b, dst); err != nil {
		return fmt.Errorf("rako: send: %w", err)
	}
	return nil
}
