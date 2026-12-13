// Package house maps Rako bridges onto woodhouse devices: one device per Rako
// room, kept in step with the bridge's status broadcasts, its scene cache and
// its configuration.
package house

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/woodhouseio/woodhouse-rako/rako"
)

const (
	defaultResyncInterval = 60 * time.Second
	defaultReloadInterval = 10 * time.Minute
	defaultOfflineAfter   = 3
)

// Registry is where room devices are published. *bridges.Bridge implements
// it.
type Registry interface {
	AddDevice(device *bridges.Device) error
	RemoveDevice(id string) error
}

// BridgeOptions configures a Bridge.
type BridgeOptions struct {
	// Client reaches the bridge (Host is the bridge IP address).
	Client rako.ClientConfig
	// ResyncInterval is how often the scene cache is read (default 60s).
	ResyncInterval time.Duration
	// ReloadInterval is how often the configuration is re-read (default
	// 10 min).
	ReloadInterval time.Duration
	// OfflineAfter is the number of consecutive failed polls after which the
	// room devices go offline (default 3).
	OfflineAfter int
	// ReadOnly refuses every control command with ErrReadOnly. State is
	// still read and published.
	ReadOnly bool
}

// ErrReadOnly is returned for writes when the bridge runs read-only.
var ErrReadOnly = errors.New("rako bridge is read-only: control commands are disabled")

func (o *BridgeOptions) defaults() {
	if o.ResyncInterval == 0 {
		o.ResyncInterval = defaultResyncInterval
	}
	if o.ReloadInterval == 0 {
		o.ReloadInterval = defaultReloadInterval
	}
	if o.OfflineAfter == 0 {
		o.OfflineAfter = defaultOfflineAfter
	}
}

// NormMAC reduces a MAC address to lowercase hex digits: discovery replies
// give 00-04-A3-..., rako.xml gives 00:04:A3:....
func NormMAC(s string) string {
	var sb strings.Builder
	for _, c := range strings.ToLower(s) {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			sb.WriteRune(c)
		}
	}
	return sb.String()
}

// loaded is everything read from a bridge at once.
type loaded struct {
	cfg    *rako.Config
	scenes map[int]int
	udp    *rako.CacheReply
}

func (l *loaded) mac() string { return NormMAC(l.cfg.Info.HostMAC) }

// load reads rako.xml (required), then the UDP cache query (stored levels and
// scenes) and /scenes.htm. Failures of the optional reads are logged and leave
// the data unknown.
func load(ctx context.Context, cl *rako.Client, lg *log.Context) (*loaded, error) {
	cfg, err := cl.FetchConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read rako.xml: %w", err)
	}
	l := &loaded{cfg: cfg}
	udp, err := cl.QueryCache(ctx)
	switch {
	case err != nil:
		lg.Warnf("cache query failed: %s", err)
	case len(udp.Problems) > 0:
		lg.Warnf("cache query problems: %v", udp.Problems)
		fallthrough
	default:
		l.udp = udp
	}
	if l.udp != nil && l.udp.HaveScenes {
		l.scenes = l.udp.Scenes
	} else if l.scenes, err = cl.FetchScenes(ctx); err != nil {
		lg.Warnf("scene cache read failed: %s", err)
	}
	return l, nil
}

// Bridge is one Rako bridge and its room devices.
type Bridge struct {
	mac  string
	name string
	log  *log.Context
	reg  Registry
	conn *rako.Conn
	opts BridgeOptions
	kick chan struct{}
	// handled counts status frames processed (for tests and diagnostics).
	handled atomic.Int64

	mu        sync.Mutex // guards everything below
	client    *rako.Client
	host      string
	dbVersion string
	state     *rako.BridgeState
	rooms     map[int]*Room
	fails     int
	offline   bool
}

// newBridge builds the room devices from what was loaded and registers them.
func newBridge(reg Registry, conn *rako.Conn, opts BridgeOptions, ld *loaded) (*Bridge, error) {
	opts.defaults()
	mac := ld.mac()
	if mac == "" {
		return nil, fmt.Errorf("rako.xml has no hostMAC")
	}
	cl, err := rako.NewClient(conn, opts.Client)
	if err != nil {
		return nil, err
	}
	b := &Bridge{
		mac:       mac,
		name:      strings.TrimSpace(ld.cfg.Info.HostName),
		log:       log.NewContext(log.DefaultLogger, "bridge-"+mac, log.DebugLevel),
		reg:       reg,
		conn:      conn,
		opts:      opts,
		kick:      make(chan struct{}, 1),
		client:    cl,
		host:      opts.Client.Host,
		dbVersion: ld.cfg.Info.DBVersion,
		state:     rako.NewBridgeState(ld.cfg, ld.scenes, ld.udp),
		rooms:     map[int]*Room{},
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, cr := range ld.cfg.Rooms {
		b.addRoom(cr, b.state.Rooms[cr.ID])
	}
	b.log.Infof("%q at %s: %d rooms", b.name, b.host, len(b.rooms))
	return b, nil
}

// MAC is the normalised bridge MAC address, the bridge's identity.
func (b *Bridge) MAC() string { return b.mac }

// Host is the bridge's current IP address.
func (b *Bridge) Host() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.host
}

// Rooms returns the room devices by Rako room number.
func (b *Bridge) Rooms() map[int]*Room {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[int]*Room, len(b.rooms))
	for k, v := range b.rooms {
		out[k] = v
	}
	return out
}

// Send implements sender.
func (b *Bridge) Send(ctx context.Context, room, ch int, cmd byte, data []byte) error {
	b.mu.Lock()
	cl, readOnly := b.client, b.opts.ReadOnly
	b.mu.Unlock()
	if readOnly {
		return ErrReadOnly
	}
	return cl.Send(ctx, room, ch, cmd, data)
}

// Rebind points the bridge at a new IP address (a DHCP move). The devices are
// unchanged.
func (b *Bridge) Rebind(opts BridgeOptions) error {
	cl, err := rako.NewClient(b.conn, opts.Client)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.log.Infof("address changed %s -> %s", b.host, opts.Client.Host)
	b.client, b.host = cl, opts.Client.Host
	for _, r := range b.rooms {
		r.SetWebURL(b.host)
	}
	return nil
}

// addRoom builds and registers one room device. b.mu must be held.
func (b *Bridge) addRoom(cr rako.Room, rs *rako.RoomState) {
	room, err := newRoom(b.mac, cr, rs, b)
	if err != nil {
		b.log.Errorf("room %d: %s", cr.ID, err)
		return
	}
	room.SetWebURL(b.host)
	if b.offline {
		room.SetOnline(false)
	}
	if err := b.reg.AddDevice(room.Device()); err != nil {
		b.log.Errorf("room %d: add %s: %s", cr.ID, room.ID(), err)
		room.Close()
		return
	}
	b.rooms[cr.ID] = room
}

// removeRoom unregisters a room device. b.mu must be held.
func (b *Bridge) removeRoom(num int) {
	room := b.rooms[num]
	delete(b.rooms, num)
	if err := b.reg.RemoveDevice(room.ID()); err != nil {
		b.log.Errorf("room %d: remove %s: %s", num, room.ID(), err)
		room.Close()
	}
}

// HandleStatus applies a status frame from the bridge (or a duplicate from
// the Rako app) and publishes what changed.
func (b *Bridge) HandleStatus(ev rako.StatusEvent) {
	defer b.handled.Add(1) // runs after the unlock below
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pollOK() // any frame shows the bridge is alive
	f := ev.Frame
	rs, _ := b.state.Apply(f)
	if rs == nil {
		b.log.Debugf("ignored frame: %s", f)
		return
	}
	b.log.Debugf("%s -> %s", f, rs.Summary())
	if room := b.rooms[rs.ID]; room != nil {
		room.Update(rs, &f)
	}
	if b.state.StaleStored {
		b.state.StaleStored = false
		select {
		case b.kick <- struct{}{}:
		default:
		}
	}
}

// pollOK records a successful poll or a received frame. b.mu must be held.
func (b *Bridge) pollOK() {
	b.fails = 0
	if !b.offline {
		return
	}
	b.offline = false
	b.log.Infof("online again")
	for _, r := range b.rooms {
		r.SetOnline(true)
	}
}

// pollFailed records a failed poll. b.mu must be held.
func (b *Bridge) pollFailed(err error) {
	b.fails++
	b.log.Warnf("poll failed (%d): %s", b.fails, err)
	if b.fails < b.opts.OfflineAfter || b.offline {
		return
	}
	b.offline = true
	b.log.Warnf("offline after %d failed polls", b.fails)
	for _, r := range b.rooms {
		r.SetOnline(false)
	}
}

// Resync reads the scene cache and applies it to the rooms whose last known
// change was a scene (or whose scene is unknown). A level change does not
// update the cache, so other rooms are left alone.
func (b *Bridge) Resync(ctx context.Context) error {
	b.mu.Lock()
	cl := b.client
	b.mu.Unlock()
	scenes, err := cl.FetchScenes(ctx)

	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.pollFailed(err)
		return err
	}
	b.pollOK()
	for _, rs := range b.state.SortedRooms() {
		if !rs.SceneChange && rs.Scene != rako.SceneUnknown {
			continue
		}
		s, ok := scenes[rs.ID]
		if !ok || (rs.SceneChange && rs.Scene == s) {
			continue
		}
		b.log.Infof("room %d: scene cache says scene %d (was %d)", rs.ID, s, rs.Scene)
		rs.SetScene(s)
		if room := b.rooms[rs.ID]; room != nil {
			room.Update(rs, nil)
		}
	}
	return nil
}

// Reload re-reads the configuration and cache. Rooms whose devices would have
// a different shape (channels or their grouping, names, types) are removed
// and rebuilt, new rooms are added and vanished rooms removed; everything else
// is updated in place.
func (b *Bridge) Reload(ctx context.Context) error {
	b.mu.Lock()
	cl := b.client
	b.mu.Unlock()
	ld, err := load(ctx, cl, b.log)

	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		b.pollFailed(err)
		return err
	}
	b.pollOK()
	if got := ld.mac(); got != b.mac {
		err := fmt.Errorf("host %s now reports MAC %q, not %q", b.host, got, b.mac)
		b.log.Errorf("%s", err)
		return err
	}
	if len(ld.cfg.Rooms) == 0 && len(b.rooms) > 0 {
		err := fmt.Errorf("rako.xml has no rooms; keeping %d", len(b.rooms))
		b.log.Warnf("%s", err)
		return err
	}
	if ld.cfg.Info.DBVersion != b.dbVersion {
		b.log.Infof("database version %q -> %q", b.dbVersion, ld.cfg.Info.DBVersion)
	}
	b.dbVersion = ld.cfg.Info.DBVersion

	next := rako.NewBridgeState(ld.cfg, ld.scenes, ld.udp)
	seen := map[int]bool{}
	for _, cr := range ld.cfg.Rooms {
		seen[cr.ID] = true
		nrs := next.Rooms[cr.ID]
		room := b.rooms[cr.ID]
		if room != nil && room.shape == roomShape(cr) {
			if old := b.state.Rooms[cr.ID]; old != nil {
				_, cached := ld.scenes[cr.ID]
				carryOver(old, nrs, cached)
			}
			room.dev.Info.Name.Set(roomTitle(cr))
			room.setSceneOptions(nrs)
			room.Update(nrs, nil)
			continue
		}
		if room != nil {
			b.log.Infof("room %d changed shape, rebuilding", cr.ID)
			b.removeRoom(cr.ID)
		} else {
			b.log.Infof("room %d is new", cr.ID)
		}
		b.addRoom(cr, nrs)
	}
	for num := range b.rooms {
		if !seen[num] {
			b.log.Infof("room %d is gone, removing", num)
			b.removeRoom(num)
		}
	}
	b.state = next
	return nil
}

// carryOver keeps what the old model knew about a room across a reload:
// levels set directly are not in the scene cache, and neither are the
// levels after a fade.
func carryOver(old, nw *rako.RoomState, cached bool) {
	switch {
	case old.SceneChange:
		if !cached {
			nw.SetScene(old.Scene) // stored levels may have changed
		}
	case old.Scene == rako.SceneUnknown && cached:
		// the cache describes the room
	default:
		nw.Scene, nw.SceneChange = old.Scene, false
		for _, c := range nw.Channels {
			if oc := old.Channel(c.ID); oc != nil {
				c.Level = oc.Level
			}
		}
	}
}

// Run polls until the context ends: the scene cache every ResyncInterval and
// the configuration every ReloadInterval (or at once after a STORE frame).
func (b *Bridge) Run(ctx context.Context) {
	resync := time.NewTicker(b.opts.ResyncInterval)
	defer resync.Stop()
	reload := time.NewTicker(b.opts.ReloadInterval)
	defer reload.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-resync.C:
			b.Resync(ctx)
		case <-reload.C:
			b.Reload(ctx)
		case <-b.kick:
			b.Reload(ctx)
		}
	}
}

// Close closes the room devices (not needed after RemoveDevice).
func (b *Bridge) Close() {
	b.mu.Lock()
	rooms := b.rooms
	b.rooms = map[int]*Room{}
	b.mu.Unlock()
	for _, r := range rooms {
		r.Close()
	}
}
