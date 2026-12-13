package house

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/woodhouseio/woodhouse-rako/rako"
)

const (
	defaultDiscoveryInterval = 5 * time.Minute
	defaultDiscoveryWait     = 3 * time.Second
	defaultHostRetry         = 30 * time.Second
)

// ManagerConfig configures a Manager.
type ManagerConfig struct {
	// Conn is the shared UDP socket (port 9761 in production).
	Conn *rako.Conn
	// Registry receives the room devices.
	Registry Registry
	// Hosts are bridge IP addresses to use without waiting for discovery.
	Hosts []string
	// DiscoveryInterval is how often to broadcast for bridges (default
	// 5 min). Discovery is best effort.
	DiscoveryInterval time.Duration
	// DiscoveryWait is how long to collect replies (default 3s).
	DiscoveryWait time.Duration
	// DiscoveryDst is where "DXH" is sent (default: the broadcast address).
	DiscoveryDst *net.UDPAddr
	// HostRetry is how often unreachable --host addresses are retried
	// (default 30s).
	HostRetry time.Duration
	// Options returns the bridge options for an address. The default only
	// sets the client's Host.
	Options func(host string) BridgeOptions
}

// Manager finds Rako bridges, keeps one Bridge per bridge MAC and routes
// status frames to them.
type Manager struct {
	cfg ManagerConfig
	log *log.Context
	wg  sync.WaitGroup

	mu      sync.Mutex
	byMAC   map[string]*Bridge
	hostMAC map[string]string // configured host -> MAC once connected
}

// NewManager builds a Manager.
func NewManager(cfg ManagerConfig) *Manager {
	if cfg.DiscoveryInterval == 0 {
		cfg.DiscoveryInterval = defaultDiscoveryInterval
	}
	if cfg.DiscoveryWait == 0 {
		cfg.DiscoveryWait = defaultDiscoveryWait
	}
	if cfg.DiscoveryDst == nil {
		cfg.DiscoveryDst = rako.BroadcastAddr()
	}
	if cfg.HostRetry == 0 {
		cfg.HostRetry = defaultHostRetry
	}
	if cfg.Options == nil {
		cfg.Options = func(host string) BridgeOptions {
			return BridgeOptions{Client: rako.ClientConfig{Host: host}}
		}
	}
	return &Manager{
		cfg:     cfg,
		log:     log.NewContext(log.DefaultLogger, "manager", log.DebugLevel),
		byMAC:   map[string]*Bridge{},
		hostMAC: map[string]string{},
	}
}

// Bridges returns the known bridges by normalised MAC.
func (m *Manager) Bridges() map[string]*Bridge {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]*Bridge, len(m.byMAC))
	for k, v := range m.byMAC {
		out[k] = v
	}
	return out
}

// Run connects to the configured hosts, discovers bridges periodically and
// routes status frames until the context ends. It returns once the bridges'
// loops have stopped.
func (m *Manager) Run(ctx context.Context) {
	defer m.wg.Wait()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.routeStatus(ctx)
	}()

	m.connectHosts(ctx)
	m.discover(ctx)

	retry := time.NewTicker(m.cfg.HostRetry)
	defer retry.Stop()
	disco := time.NewTicker(m.cfg.DiscoveryInterval)
	defer disco.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			m.connectHosts(ctx)
		case <-disco.C:
			m.discover(ctx)
		}
	}
}

// routeStatus hands each status event to the bridge whose address sent it. The
// Rako phone app re-broadcasts frames from its own address: those go to the
// only bridge when there is exactly one, and are dropped otherwise.
func (m *Manager) routeStatus(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-m.cfg.Conn.Status():
			if !ok {
				return
			}
			m.route(ev)
		}
	}
}

func (m *Manager) route(ev rako.StatusEvent) {
	ip := ev.Src.IP.String()
	m.mu.Lock()
	list := make([]*Bridge, 0, len(m.byMAC))
	for _, b := range m.byMAC {
		list = append(list, b)
	}
	m.mu.Unlock()
	for _, b := range list {
		if b.Host() == ip {
			b.HandleStatus(ev)
			return
		}
	}
	if len(list) == 1 {
		list[0].HandleStatus(ev)
		return
	}
	m.log.Debugf("dropped frame from %s (%d bridges known): %s", ip, len(list), ev.Frame)
}

func (m *Manager) connectHosts(ctx context.Context) {
	for _, h := range m.cfg.Hosts {
		m.mu.Lock()
		_, done := m.hostMAC[h]
		m.mu.Unlock()
		if done {
			continue
		}
		mac, err := m.connect(ctx, h, "")
		if err != nil {
			m.log.Warnf("host %s: %s", h, err)
			continue
		}
		m.mu.Lock()
		m.hostMAC[h] = mac
		m.mu.Unlock()
	}
}

// discover broadcasts for bridges and connects to new ones, or follows a
// known bridge to a new address.
func (m *Manager) discover(ctx context.Context) {
	devs, err := m.cfg.Conn.Discover(ctx, m.cfg.DiscoveryDst, m.cfg.DiscoveryWait)
	if err != nil && ctx.Err() == nil {
		m.log.Warnf("discovery: %s", err)
	}
	for _, d := range devs {
		if ctx.Err() != nil {
			return
		}
		ip, mac := d.IP.String(), NormMAC(d.MAC)
		if d.Hub {
			m.log.Infof("ignoring Rako Hub %q at %s (not supported)", d.Name, ip)
			continue
		}
		m.mu.Lock()
		b := m.byMAC[mac]
		m.mu.Unlock()
		switch {
		case b == nil:
			m.log.Infof("discovered %q at %s", d.Name, ip)
			if _, err := m.connect(ctx, ip, mac); err != nil {
				m.log.Warnf("discovered %s: %s", ip, err)
			}
		case b.Host() != ip:
			if err := b.Rebind(m.cfg.Options(ip)); err != nil {
				m.log.Warnf("rebind %s: %s", ip, err)
			}
		}
	}
}

// connect reads the bridge at host and starts a Bridge for it unless that bridge
// (by MAC) is already known, in which case it is moved to host. It returns the
// bridge MAC.
func (m *Manager) connect(ctx context.Context, host, hintMAC string) (string, error) {
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("not an IP address")
	}
	opts := m.cfg.Options(ip.String())
	cl, err := rako.NewClient(m.cfg.Conn, opts.Client)
	if err != nil {
		return "", err
	}
	ld, err := load(ctx, cl, m.log)
	if err != nil {
		return "", err
	}
	mac := ld.mac()
	if mac == "" {
		return "", fmt.Errorf("rako.xml has no hostMAC")
	}
	if hintMAC != "" && hintMAC != mac {
		m.log.Warnf("%s: discovery said MAC %s, rako.xml says %s", ip, hintMAC, mac)
	}

	m.mu.Lock()
	existing := m.byMAC[mac]
	m.mu.Unlock()
	if existing != nil {
		if existing.Host() != ip.String() {
			return mac, existing.Rebind(opts)
		}
		return mac, nil
	}

	b, err := newBridge(m.cfg.Registry, m.cfg.Conn, opts, ld)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	m.byMAC[mac] = b
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		b.Run(ctx)
	}()
	return mac, nil
}
