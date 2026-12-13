package house

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/bridges/services"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/values"
	"github.com/woodhouseio/woodhouse-rako/internal/fakebridge"
	"github.com/woodhouseio/woodhouse-rako/rako"
)

// Device IDs of the test configuration: bridge MAC 00:00:5E:00:53:01.
const (
	livingID = "rako00005e005301r9"
	gardenID = "rako00005e005301r13"
)

// testXML: room 9 "Living Room" has a dimmer, RGBW channels and two named
// scenes; room 13 "Front Garden" has one switch. Levels are per scene 1-4.
const testXML = `<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC><dbVersion>1</dbVersion></info><rooms>
<Room id="9"><Title>Living Room</Title>
<Scene id="1"><Name>Evening</Name></Scene><Scene id="2"><Name>Reading</Name></Scene>
<Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>FF804000</Levels></Channel>
<Channel id="2"><type>Default</type><Name>Red</Name><Levels>FF000000</Levels></Channel>
<Channel id="3"><type>Default</type><Name> green </Name><Levels>00FF0000</Levels></Channel>
<Channel id="4"><type>Default</type><Name>BLUE</Name><Levels>0000FF00</Levels></Channel>
<Channel id="5"><type>Default</type><Name>White</Name><Levels>000000FF</Levels></Channel>
</Room>
<Room id="13"><Title>Front Garden</Title>
<Channel id="1"><type>Switch</type><Name>Porch</Name><Levels>FF000000</Levels></Channel>
</Room>
</rooms></rako>`

// fakeReg is a Registry that records what was published.
type fakeReg struct {
	mu      sync.Mutex
	devices map[string]*bridges.Device
	removed []string
}

func newFakeReg() *fakeReg { return &fakeReg{devices: map[string]*bridges.Device{}} }

func (f *fakeReg) AddDevice(d *bridges.Device) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.devices[d.ID()]; ok {
		return errors.New("device id already exists")
	}
	f.devices[d.ID()] = d
	return nil
}

func (f *fakeReg) RemoveDevice(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.devices[id]
	if !ok {
		return errors.New("device id not found")
	}
	delete(f.devices, id)
	f.removed = append(f.removed, id)
	d.Close()
	return nil
}

func (f *fakeReg) device(id string) *bridges.Device {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.devices[id]
}

func (f *fakeReg) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.devices {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// rig is a Conn, a fake bridge and a Bridge wired to a fake registry. Status
// frames reach the Bridge through the real socket and Manager routing.
type rig struct {
	t      *testing.T
	fb     *fakebridge.Bridge
	conn   *rako.Conn
	reg    *fakeReg
	mgr    *Manager
	bridge *Bridge
	to     *net.UDPAddr
}

func newRig(t *testing.T, xml string, cache map[int]int) *rig {
	t.Helper()
	identifyFor = 100 * time.Millisecond
	fb := fakebridge.New(t)
	fb.SetXML(xml)
	fb.SetSceneCache(cache)
	conn, err := rako.ListenConn(rako.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	reg := newFakeReg()
	mgr := NewManager(ManagerConfig{
		Conn:         conn,
		Registry:     reg,
		Hosts:        []string{"127.0.0.1"},
		DiscoveryDst: fb.UDPAddr(),
		Options: func(host string) BridgeOptions {
			cc := fb.ClientConfig()
			cc.Host = host
			// Polling is driven by the tests.
			return BridgeOptions{Client: cc, ResyncInterval: time.Hour, ReloadInterval: time.Hour}
		},
		DiscoveryWait: 100 * time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		conn.Close()
		for _, id := range reg.ids() {
			reg.device(id).Close()
		}
	})
	r := &rig{t: t, fb: fb, conn: conn, reg: reg, mgr: mgr, to: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: conn.Addr().Port}}
	waitFor(t, "bridge to be built", func() bool {
		r.bridge = mgr.Bridges()["00005e005301"]
		return r.bridge != nil
	})
	return r
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// emit sends an 'S' frame from the fake bridge and waits until the Bridge has
// processed it (a marker frame follows it).
func (r *rig) emit(room, ch int, cmd byte, data ...byte) {
	r.t.Helper()
	before := r.bridge.handled.Load()
	r.fb.Emit(r.to, fakebridge.SFrame(room, ch, cmd, data...))
	waitFor(r.t, "status frame to be handled", func() bool { return r.bridge.handled.Load() > before })
}

func (r *rig) living() *bridges.Device { return r.reg.device(livingID) }
func (r *rig) garden() *bridges.Device { return r.reg.device(gardenID) }

func lightOf(dev *bridges.Device, ep string) *services.Light {
	return dev.Endpoint(ep).Service("light").(*services.Light)
}

func modeOf(dev *bridges.Device) *services.Mode {
	return dev.Root().Service("scene").(*services.Mode)
}

func action(dev *bridges.Device, ep, svc string, a any) error {
	req := &clientsapi.ActionRequest{EndpointId: ep, ServiceId: svc}
	switch a := a.(type) {
	case *clientsapi.WriteAction:
		req.Action = &clientsapi.ActionRequest_Write{Write: a}
	case *clientsapi.CommandAction:
		req.Action = &clientsapi.ActionRequest_Command{Command: a}
	}
	_, err := dev.HandleAction(req, nil)
	return err
}

func write(dev *bridges.Device, ep, svc string, fields ...*clientsapi.FieldValue) error {
	return action(dev, ep, svc, &clientsapi.WriteAction{Values: fields})
}

func command(dev *bridges.Device, ep, svc, id string, params ...*clientsapi.FieldValue) error {
	return action(dev, ep, svc, &clientsapi.CommandAction{Id: id, Params: params})
}

// frames returns the R frames received by the fake bridge, as
// "room/ch/cmd/data" strings.
func (r *rig) frames() []string {
	var out []string
	for _, f := range r.fb.Received() {
		out = append(out, fmt.Sprintf("%d/%d/0x%02x/%x", f.Room, f.Ch, f.Cmd, f.Data))
	}
	return out
}

func (r *rig) wantFrames(want ...string) {
	r.t.Helper()
	got := r.frames()
	if !slices.Equal(got, want) {
		r.t.Fatalf("frames\n got %v\nwant %v", got, want)
	}
}

// fullState returns the device's full state as it would be sent to the core.
func fullState(t *testing.T, dev *bridges.Device) *clientsapi.Device {
	t.Helper()
	ch := make(chan *clientsapi.Device, 16)
	dev.Init(func(state *clientsapi.Device) { ch <- state })
	dev.SendFullState()
	for {
		select {
		case s := <-ch:
			if s.GetFullState() {
				return s
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no full state sent")
		}
	}
}

func endpointByID(d *clientsapi.Device, id string) *clientsapi.Endpoint {
	for _, ep := range d.GetEndpoints() {
		if ep.GetId() == id {
			return ep
		}
	}
	return nil
}

func serviceIDs(ep *clientsapi.Endpoint) []string {
	var ids []string
	for _, s := range ep.GetServices() {
		ids = append(ids, s.GetId())
	}
	slices.Sort(ids)
	return ids
}

func TestDevicesBuilt(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	if got, want := r.reg.ids(), []string{gardenID, livingID}; !slices.Equal(got, want) {
		t.Fatalf("devices %v, want %v", got, want)
	}

	living := fullState(t, r.living())
	var eps []string
	for _, ep := range living.GetEndpoints() {
		eps = append(eps, ep.GetId())
	}
	if want := []string{"0", "c1", "colour"}; !slices.Equal(eps, want) {
		t.Errorf("living room endpoints %v, want %v", eps, want)
	}
	root := endpointByID(living, "0")
	if got, want := serviceIDs(root), []string{"identify", "info", "online", "scene"}; !slices.Equal(got, want) {
		t.Errorf("root services %v, want %v", got, want)
	}
	if got := r.living().Info.Name.Get(); got != "Living Room" {
		t.Errorf("name %q", got)
	}
	if got, want := modeOf(r.living()).Value.Options(), []string{"Off", "Evening", "Reading", "Scene 3", "Scene 4", "Custom", "Unknown"}; !slices.Equal(got, want) {
		t.Errorf("scene options %v, want %v", got, want)
	}
	if got := endpointByID(living, "c1").GetLabel(); got != "Lamp" {
		t.Errorf("c1 label %q", got)
	}
	if got := endpointByID(living, "colour").GetLabel(); got != "Colour" {
		t.Errorf("colour label %q", got)
	}
	if got, want := serviceIDs(endpointByID(living, "c1")), []string{"light"}; !slices.Equal(got, want) {
		t.Errorf("c1 services %v", got)
	}
	lamp, colour := lightOf(r.living(), "c1"), lightOf(r.living(), "colour")
	if lamp.Brightness == nil || lamp.Color != nil {
		t.Error("lamp should have brightness only")
	}
	if colour.Brightness == nil || colour.Color == nil {
		t.Error("colour light should have brightness and hs colour")
	}

	garden := fullState(t, r.garden())
	if got, want := serviceIDs(endpointByID(garden, "c1")), []string{"on_off"}; !slices.Equal(got, want) {
		t.Errorf("garden c1 services %v, want %v", got, want)
	}
	if got := endpointByID(garden, "c1").GetLabel(); got != "Porch" {
		t.Errorf("garden label %q", got)
	}
	if got := len(garden.GetEndpoints()); got != 2 {
		t.Errorf("garden has %d endpoints", got)
	}
}

func TestInitialStateFromSceneCache(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	if got := modeOf(r.living()).Value.Get(); got != "Evening" {
		t.Errorf("scene %q", got)
	}
	lamp := lightOf(r.living(), "c1")
	if !lamp.On.Get() || lamp.Brightness.Get() != 100 {
		t.Errorf("lamp on=%v brightness=%d", lamp.On.Get(), lamp.Brightness.Get())
	}
	colour := lightOf(r.living(), "colour")
	hs, _ := colour.Color.Get()
	if !colour.On.Get() || colour.Brightness.Get() != 100 || hs == nil || hs.Hue != 0 || hs.Sat != 100 {
		t.Errorf("colour on=%v brightness=%d hs=%v", colour.On.Get(), colour.Brightness.Get(), hs)
	}
	// Room 13 is not in the cache: scene and levels are unknown.
	if got := modeOf(r.garden()).Value.Get(); got != "Unknown" {
		t.Errorf("garden scene %q", got)
	}
	if r.garden().Endpoint("c1").Service("on_off").(*services.OnOff).On.Get() {
		t.Error("garden porch should not be on")
	}
}

func TestStatusFramesUpdateAttributes(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	lamp := lightOf(r.living(), "c1")
	mode := modeOf(r.living())
	porch := r.garden().Endpoint("c1").Service("on_off").(*services.OnOff)

	r.emit(9, 0, rako.CmdSetScene, 0, 2) // scene 2: lamp 0x80
	if mode.Value.Get() != "Reading" || lamp.Brightness.Get() != 50 || !lamp.On.Get() {
		t.Errorf("scene 2: mode %q brightness %d on %v", mode.Value.Get(), lamp.Brightness.Get(), lamp.On.Get())
	}
	hs, _ := lightOf(r.living(), "colour").Color.Get()
	if hs == nil || hs.Hue != 120 {
		t.Errorf("scene 2 should be green, got %v", hs)
	}

	r.emit(9, 1, rako.CmdLevelSet, 0x40, 0x40) // legacy per-channel level
	if mode.Value.Get() != "Custom" || lamp.Brightness.Get() != 25 {
		t.Errorf("level: mode %q brightness %d", mode.Value.Get(), lamp.Brightness.Get())
	}
	r.emit(9, 1, rako.CmdSetLevel, 1, 0) // new-style, off
	if lamp.On.Get() || lamp.Brightness.Get() != 0 {
		t.Errorf("off: on %v brightness %d", lamp.On.Get(), lamp.Brightness.Get())
	}

	r.emit(13, 0, rako.CmdSC1) // legacy SC1 = scene 1
	if !porch.On.Get() || modeOf(r.garden()).Value.Get() != "Scene 1" {
		t.Errorf("porch on %v mode %q", porch.On.Get(), modeOf(r.garden()).Value.Get())
	}
	r.emit(13, 0, rako.CmdOff)
	if porch.On.Get() || modeOf(r.garden()).Value.Get() != "Off" {
		t.Errorf("porch on %v mode %q", porch.On.Get(), modeOf(r.garden()).Value.Get())
	}
	if !r.living().Online.Online.Get() {
		t.Error("should be online")
	}
}

func TestColourStateFromChannelLevels(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 4}) // scene 4: white only
	colour := lightOf(r.living(), "colour")
	if !colour.On.Get() || colour.Brightness.Get() != 100 {
		t.Fatalf("white scene: on %v brightness %d", colour.On.Get(), colour.Brightness.Get())
	}
	hs, _ := colour.Color.Get()
	if hs == nil || hs.Sat != 0 {
		t.Errorf("white scene hs %v", hs)
	}
	r.emit(9, 5, rako.CmdSetLevel, 1, 0)    // W 0
	r.emit(9, 2, rako.CmdSetLevel, 1, 0)    // R 0
	r.emit(9, 3, rako.CmdSetLevel, 1, 0x80) // G 50%
	r.emit(9, 4, rako.CmdSetLevel, 1, 0)    // B 0
	hs, _ = colour.Color.Get()
	if hs == nil || hs.Hue != 120 || hs.Sat != 100 || colour.Brightness.Get() != 50 {
		t.Errorf("green 50%%: hs %v brightness %d", hs, colour.Brightness.Get())
	}
	r.emit(9, 3, rako.CmdSetLevel, 1, 0)
	if colour.On.Get() || colour.Brightness.Get() != 0 {
		t.Errorf("all off: on %v brightness %d", colour.On.Get(), colour.Brightness.Get())
	}
	hs, _ = colour.Color.Get()
	if hs == nil || hs.Hue != 120 {
		t.Errorf("colour should be kept when off, got %v", hs)
	}
}

func TestUnknownLevelLeavesBrightness(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	lamp := lightOf(r.living(), "c1")
	porch := r.garden().Endpoint("c1").Service("on_off").(*services.OnOff)

	r.emit(9, 1, rako.CmdLevelSet, 0x40, 0x40)
	r.emit(9, 1, rako.CmdFadeDown)
	if !lamp.On.Get() || lamp.Brightness.Get() != 25 {
		t.Errorf("after fade down: on %v brightness %d (want unchanged)", lamp.On.Get(), lamp.Brightness.Get())
	}

	r.emit(9, 1, rako.CmdLevelSet, 0, 0)
	if lamp.On.Get() {
		t.Fatal("lamp should be off")
	}
	r.emit(9, 1, rako.CmdFadeUp)
	if !lamp.On.Get() || lamp.Brightness.Get() != 0 {
		t.Errorf("after fade up: on %v brightness %d (want on, brightness untouched)", lamp.On.Get(), lamp.Brightness.Get())
	}

	// Never known: fade up room 13 sets on, brightness stays unpublished.
	r.emit(13, 0, rako.CmdFadeUp)
	if !porch.On.Get() {
		t.Error("porch should be on after fade up")
	}
	if got := modeOf(r.garden()).Value.Get(); got != "Unknown" {
		t.Errorf("garden scene %q", got)
	}

	// A light that was never known keeps its assumed 0% through a fade up.
	r2 := newRig(t, testXML, nil)
	lamp2 := lightOf(r2.living(), "c1")
	r2.emit(9, 0, rako.CmdFadeUp)
	if !lamp2.On.Get() || lamp2.Brightness.Get() != 0 {
		t.Errorf("unknown lamp: on %v brightness %d", lamp2.On.Get(), lamp2.Brightness.Get())
	}
}

func TestUnknownStateIsAssumedOff(t *testing.T) {
	r := newRig(t, testXML, nil) // empty scene cache: nothing known
	lamp := lightOf(r.living(), "c1")
	colour := lightOf(r.living(), "colour")
	porch := r.garden().Endpoint("c1").Service("on_off").(*services.OnOff)

	if !lamp.On.IsSet() || lamp.On.Get() || !lamp.Brightness.IsSet() || lamp.Brightness.Get() != 0 {
		t.Errorf("lamp: on set %v %v, brightness set %v %d", lamp.On.IsSet(), lamp.On.Get(), lamp.Brightness.IsSet(), lamp.Brightness.Get())
	}
	hs, _ := colour.Color.Get()
	if !colour.On.IsSet() || colour.On.Get() || colour.Brightness.Get() != 0 || hs == nil || hs.GetSat() != 0 {
		t.Errorf("colour: on set %v %v, brightness %d, hs %v", colour.On.IsSet(), colour.On.Get(), colour.Brightness.Get(), hs)
	}
	if !porch.On.IsSet() || porch.On.Get() {
		t.Errorf("porch: on set %v %v", porch.On.IsSet(), porch.On.Get())
	}

	// Real state replaces the assumption.
	r.emit(9, 1, rako.CmdLevelSet, 0x80, 0x80)
	if !lamp.On.Get() || lamp.Brightness.Get() != 50 {
		t.Errorf("lamp after level: on %v brightness %d", lamp.On.Get(), lamp.Brightness.Get())
	}
	r.emit(13, 0, rako.CmdSC1)
	if !porch.On.Get() {
		t.Error("porch should be on after scene 1")
	}

	// Known state at startup is not overwritten.
	r2 := newRig(t, testXML, map[int]int{13: 1})
	if p := r2.garden().Endpoint("c1").Service("on_off").(*services.OnOff); !p.On.Get() {
		t.Error("known porch state was overwritten by the assumption")
	}
}

func TestLightWrites(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	lamp := lightOf(r.living(), "c1")

	// on=false
	if err := write(r.living(), "c1", "light", values.Field("on", values.Bool(false))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/0100")
	// Not optimistic: state still follows the old (scene) state.
	if !lamp.On.Get() || lamp.Brightness.Get() != 100 {
		t.Errorf("state changed without an echo: on %v brightness %d", lamp.On.Get(), lamp.Brightness.Get())
	}

	// brightness attribute write, 50% -> 0x80
	r.fb.Reset()
	if err := write(r.living(), "c1", "light", values.Field("brightness", values.Int(50))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/0180")

	// set command: on + brightness, transition ignored
	r.fb.Reset()
	if err := command(r.living(), "c1", "light", "set",
		values.Field("on", values.Bool(true)), values.Field("brightness", values.Int(100)),
		values.Field("transition", values.Duration(3*time.Second))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/01ff")

	// brightness 0 means off
	r.fb.Reset()
	if err := command(r.living(), "c1", "light", "set", values.Field("brightness", values.Int(0))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/0100")

	// on without brightness: the last non-zero level, 0x40 here
	r.emit(9, 1, rako.CmdLevelSet, 0x40, 0x40)
	r.emit(9, 1, rako.CmdLevelSet, 0, 0)
	r.fb.Reset()
	if err := write(r.living(), "c1", "light", values.Field("on", values.Bool(true))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/0140")
}

func TestOnWithoutHistoryIsFull(t *testing.T) {
	r := newRig(t, testXML, nil)
	if err := write(r.living(), "c1", "light", values.Field("on", values.Bool(true))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/1/0x34/01ff")
}

func TestSwitchWrites(t *testing.T) {
	r := newRig(t, testXML, nil)
	if err := write(r.garden(), "c1", "on_off", values.Field("on", values.Bool(true))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("13/1/0x34/01ff")
	r.emit(13, 1, rako.CmdSetLevel, 1, 255) // the echo

	r.fb.Reset()
	if err := command(r.garden(), "c1", "on_off", "toggle"); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("13/1/0x34/0100")

	r.fb.Reset()
	if err := write(r.garden(), "c1", "on_off", values.Field("on", values.Bool(false))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("13/1/0x34/0100")
}

func TestColourWrites(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})

	// hs + brightness: green at 50%. Order is W, R, G, B (ch 5, 2, 3, 4).
	if err := command(r.living(), "colour", "light", "set",
		values.Field("color", values.HueSat(120, 100)), values.Field("brightness", values.Int(50))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/0100", "9/2/0x34/0100", "9/3/0x34/0180", "9/4/0x34/0100")

	// colour attribute write alone uses the last known brightness (100%,
	// from scene 1).
	r.fb.Reset()
	if err := write(r.living(), "colour", "light", values.Field("color", values.HueSat(240, 100))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/0100", "9/2/0x34/0100", "9/3/0x34/0100", "9/4/0x34/01ff")

	// Low saturation uses the white channel.
	r.fb.Reset()
	if err := command(r.living(), "colour", "light", "set",
		values.Field("color", values.HueSat(0, 0)), values.Field("brightness", values.Int(100))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/01ff", "9/2/0x34/0100", "9/3/0x34/0100", "9/4/0x34/0100")

	// brightness alone scales the last known colour (red, from scene 1).
	r.fb.Reset()
	if err := write(r.living(), "colour", "light", values.Field("brightness", values.Int(50))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/0100", "9/2/0x34/0180", "9/3/0x34/0100", "9/4/0x34/0100")

	// off
	r.fb.Reset()
	if err := write(r.living(), "colour", "light", values.Field("on", values.Bool(false))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/0100", "9/2/0x34/0100", "9/3/0x34/0100", "9/4/0x34/0100")

	// on: the last non-zero colour, red at full brightness
	r.fb.Reset()
	if err := write(r.living(), "colour", "light", values.Field("on", values.Bool(true))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/5/0x34/0100", "9/2/0x34/01ff", "9/3/0x34/0100", "9/4/0x34/0100")
}

func TestColourWriteStopsAtFirstError(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	r.fb.OnRequest(func(n int, _ rako.RequestFrame) string {
		if n == 2 {
			return "AERROR\r\n"
		}
		return "AOK\r\n"
	})
	err := command(r.living(), "colour", "light", "set", values.Field("color", values.HueSat(0, 100)))
	if !errors.Is(err, rako.ErrBridge) {
		t.Fatalf("err %v", err)
	}
	if got := len(r.fb.Received()); got != 2 {
		t.Errorf("%d frames sent, want 2", got)
	}
}

func TestModeWrites(t *testing.T) {
	r := newRig(t, testXML, nil)
	if err := write(r.living(), "0", "scene", values.Field("value", values.Enum("Reading"))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/0/0x31/0102")
	r.fb.Reset()
	if err := write(r.living(), "0", "scene", values.Field("value", values.Enum("Scene 3"))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/0/0x31/0103")
	r.fb.Reset()
	if err := write(r.living(), "0", "scene", values.Field("value", values.Enum("Off"))); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("9/0/0x31/0100")

	r.fb.Reset()
	for _, v := range []string{"Custom", "Unknown", "Nonsense"} {
		if err := write(r.living(), "0", "scene", values.Field("value", values.Enum(v))); err == nil {
			t.Errorf("write of %q should fail", v)
		}
	}
	r.wantFrames()
}

func TestIdentify(t *testing.T) {
	r := newRig(t, testXML, nil)
	ident := r.garden().Root().Service("identify").(*services.Identify)
	if ident.Identifying.Get() {
		t.Fatal("should not be identifying")
	}
	if err := command(r.garden(), "0", "identify", "identify"); err != nil {
		t.Fatal(err)
	}
	r.wantFrames("13/0/0x08/")
	if !ident.Identifying.Get() {
		t.Error("should be identifying")
	}
	waitFor(t, "identifying to clear", func() bool { return !ident.Identifying.Get() })
}

func TestBridgeErrorsReachTheCaller(t *testing.T) {
	r := newRig(t, testXML, nil)
	r.fb.OnRequest(func(int, rako.RequestFrame) string { return "AERROR\r\n" })
	err := write(r.living(), "c1", "light", values.Field("on", values.Bool(true)))
	if !errors.Is(err, rako.ErrBridge) {
		t.Errorf("light: %v", err)
	}
	if err := write(r.living(), "0", "scene", values.Field("value", values.Enum("Evening"))); !errors.Is(err, rako.ErrBridge) {
		t.Errorf("scene: %v", err)
	}
	if err := command(r.living(), "0", "identify", "identify"); !errors.Is(err, rako.ErrBridge) {
		t.Errorf("identify: %v", err)
	}
	if lightOf(r.living(), "c1").On.Get() {
		t.Error("failed write changed state")
	}
	if ident := r.living().Root().Service("identify").(*services.Identify); ident.Identifying.Get() {
		t.Error("failed identify set Identifying")
	}

	r.fb.OnRequest(func(int, rako.RequestFrame) string { return "" })
	err = write(r.living(), "c1", "light", values.Field("on", values.Bool(true)))
	if !errors.Is(err, rako.ErrTimeout) {
		t.Errorf("silence: %v", err)
	}
}

func TestReadOnlyRefusesWrites(t *testing.T) {
	r := newRig(t, testXML, nil)
	r.bridge.mu.Lock()
	r.bridge.opts.ReadOnly = true
	r.bridge.mu.Unlock()

	checks := []struct {
		what string
		err  error
	}{
		{"light", write(r.living(), "c1", "light", values.Field("on", values.Bool(true)))},
		{"scene", write(r.living(), "0", "scene", values.Field("value", values.Enum("Evening")))},
		{"identify", command(r.living(), "0", "identify", "identify")},
		{"switch", write(r.garden(), "c1", "on_off", values.Field("on", values.Bool(true)))},
	}
	for _, c := range checks {
		if !errors.Is(c.err, ErrReadOnly) {
			t.Errorf("%s: got %v, want ErrReadOnly", c.what, c.err)
		}
	}
	r.wantFrames()

	// State still flows in.
	r.emit(9, 1, rako.CmdSetLevel, rako.UseDefaultRate, 0xff)
	if !lightOf(r.living(), "c1").On.Get() {
		t.Error("status frame not applied in read-only mode")
	}
}

func TestReloadRebuildsOnlyChangedRooms(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	livingBefore, gardenBefore := r.living(), r.garden()
	ctx := context.Background()

	// Unchanged config: nothing is rebuilt.
	if err := r.bridge.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if r.living() != livingBefore || r.garden() != gardenBefore || len(r.reg.removed) != 0 {
		t.Fatal("unchanged config rebuilt devices")
	}

	// Living room gains a switch channel, the garden is retitled and a
	// scene renamed, and a new room 20 appears.
	changed := `<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC><dbVersion>2</dbVersion></info><rooms>
<Room id="9"><Title>Living Room</Title>
<Scene id="1"><Name>Evening</Name></Scene><Scene id="2"><Name>Reading</Name></Scene>
<Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>FF804000</Levels></Channel>
<Channel id="2"><type>Default</type><Name>Red</Name><Levels>FF000000</Levels></Channel>
<Channel id="3"><type>Default</type><Name>Green</Name><Levels>00FF0000</Levels></Channel>
<Channel id="4"><type>Default</type><Name>Blue</Name><Levels>0000FF00</Levels></Channel>
<Channel id="5"><type>Default</type><Name>White</Name><Levels>000000FF</Levels></Channel>
<Channel id="6"><type>Switch</type><Name>Fan</Name><Levels>FF000000</Levels></Channel>
</Room>
<Room id="13"><Title>Garden</Title><Scene id="1"><Name>Party</Name></Scene>
<Channel id="1"><type>Switch</type><Name>Porch</Name><Levels>FF000000</Levels></Channel>
</Room>
<Room id="20"><Title>Hall</Title><Channel id="1"><type>Default</type><Name>Ceiling</Name><Levels>FF000000</Levels></Channel></Room>
</rooms></rako>`
	r.fb.SetXML(changed)
	if err := r.bridge.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if r.living() == livingBefore {
		t.Error("living room should have been rebuilt")
	}
	if !slices.Equal(r.reg.removed, []string{livingID}) {
		t.Errorf("removed %v", r.reg.removed)
	}
	if r.garden() != gardenBefore {
		t.Error("garden should be updated in place")
	}
	if got := r.garden().Info.Name.Get(); got != "Garden" {
		t.Errorf("garden name %q", got)
	}
	if got, want := modeOf(r.garden()).Value.Options(), []string{"Off", "Party", "Scene 2", "Scene 3", "Scene 4", "Custom", "Unknown"}; !slices.Equal(got, want) {
		t.Errorf("garden options %v", got)
	}
	if got, want := r.reg.ids(), []string{gardenID, "rako00005e005301r20", livingID}; !slices.Equal(got, want) {
		t.Errorf("devices %v, want %v", got, want)
	}
	fan := r.living().Endpoint("c6").Service("on_off")
	if fan == nil {
		t.Error("rebuilt living room has no fan switch")
	}
	// The rebuilt room starts from the cached scene.
	if got := modeOf(r.living()).Value.Get(); got != "Evening" {
		t.Errorf("rebuilt room scene %q", got)
	}

	// A room that vanished is removed; an empty config is refused.
	r.fb.SetXML(`<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC></info><rooms></rooms></rako>`)
	if err := r.bridge.Reload(ctx); err == nil {
		t.Error("empty config should be refused")
	}
	if len(r.reg.ids()) != 3 {
		t.Errorf("devices after empty config: %v", r.reg.ids())
	}
	r.fb.SetXML(testXML)
	if err := r.bridge.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := r.reg.ids(), []string{gardenID, livingID}; !slices.Equal(got, want) {
		t.Errorf("devices after shrink %v, want %v", got, want)
	}
}

func TestReloadKeepsDirectLevels(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	r.emit(9, 1, rako.CmdLevelSet, 0x40, 0x40) // custom: not in the cache
	if err := r.bridge.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := modeOf(r.living()).Value.Get(); got != "Custom" {
		t.Errorf("scene %q", got)
	}
	if got := lightOf(r.living(), "c1").Brightness.Get(); got != 25 {
		t.Errorf("brightness %d", got)
	}
}

func TestResyncOnlyAppliesToSceneRooms(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	ctx := context.Background()
	mode := modeOf(r.living())

	// Last change was a scene (from the cache): the cache is followed.
	r.fb.SetSceneCache(map[int]int{9: 2})
	if err := r.bridge.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mode.Value.Get(); got != "Reading" {
		t.Errorf("after resync scene %q", got)
	}
	if got := lightOf(r.living(), "c1").Brightness.Get(); got != 50 {
		t.Errorf("lamp %d", got)
	}

	// A level change makes the cache stale: it must not restore the scene.
	r.emit(9, 1, rako.CmdLevelSet, 0x40, 0x40)
	r.fb.SetSceneCache(map[int]int{9: 3})
	if err := r.bridge.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := mode.Value.Get(); got != "Custom" {
		t.Errorf("custom room resynced to %q", got)
	}
	if got := lightOf(r.living(), "c1").Brightness.Get(); got != 25 {
		t.Errorf("lamp %d", got)
	}

	// A room whose scene is unknown takes the cache.
	porch := r.garden().Endpoint("c1").Service("on_off").(*services.OnOff)
	r.fb.SetSceneCache(map[int]int{9: 3, 13: 1})
	if err := r.bridge.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	if !porch.On.Get() || modeOf(r.garden()).Value.Get() != "Scene 1" {
		t.Errorf("garden: on %v mode %q", porch.On.Get(), modeOf(r.garden()).Value.Get())
	}
	if got := mode.Value.Get(); got != "Custom" {
		t.Errorf("living room changed to %q", got)
	}

	// After a fade the scene is unknown again and the cache applies.
	r.emit(13, 0, rako.CmdFadeDown)
	if got := modeOf(r.garden()).Value.Get(); got != "Unknown" {
		t.Fatalf("garden after fade %q", got)
	}
	r.fb.SetSceneCache(map[int]int{9: 3, 13: 0})
	if err := r.bridge.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	if porch.On.Get() || modeOf(r.garden()).Value.Get() != "Off" {
		t.Errorf("garden: on %v mode %q", porch.On.Get(), modeOf(r.garden()).Value.Get())
	}
}

func TestOfflineAfterThreeFailedPolls(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	ctx := context.Background()
	online := func() bool { return r.living().Online.Online.Get() }

	r.fb.FailHTTP(true)
	for i := 1; i <= 3; i++ {
		if !online() {
			t.Fatalf("offline after only %d failed polls", i-1)
		}
		if err := r.bridge.Resync(ctx); err == nil {
			t.Fatal("poll should fail")
		}
	}
	waitFor(t, "devices to go offline", func() bool { return !online() && !r.garden().Online.Online.Get() })

	// Any status frame brings the bridge back.
	r.emit(9, 0, rako.CmdSetScene, 0, 2)
	waitFor(t, "devices to come online", func() bool { return online() && r.garden().Online.Online.Get() })

	// So does a successful poll.
	for i := 0; i < 3; i++ {
		r.bridge.Resync(ctx)
	}
	waitFor(t, "devices to go offline again", func() bool { return !online() })
	r.fb.FailHTTP(false)
	if err := r.bridge.Resync(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "devices to come online again", online)
}

func TestFramesFromOtherAddressesGoToTheOnlyBridge(t *testing.T) {
	r := newRig(t, testXML, map[int]int{9: 1})
	f, err := rako.ParseStatus(fakebridge.SFrame(9, 0, rako.CmdSetScene, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	// A phone running the Rako app, TEST-NET-1.
	r.mgr.route(rako.StatusEvent{Src: &net.UDPAddr{IP: net.ParseIP("192.0.2.50"), Port: 9761}, Frame: f})
	if got := modeOf(r.living()).Value.Get(); got != "Reading" {
		t.Errorf("scene %q", got)
	}
}

func TestDiscoveryFindsBridge(t *testing.T) {
	fb := fakebridge.New(t)
	fb.SetXML(testXML)
	conn, err := rako.ListenConn(rako.ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reg := newFakeReg()
	mgr := NewManager(ManagerConfig{
		Conn:          conn,
		Registry:      reg,
		DiscoveryDst:  fb.UDPAddr(),
		DiscoveryWait: 100 * time.Millisecond,
		Options: func(host string) BridgeOptions {
			cc := fb.ClientConfig()
			cc.Host = host
			return BridgeOptions{Client: cc, ResyncInterval: time.Hour, ReloadInterval: time.Hour}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
		for _, id := range reg.ids() {
			reg.device(id).Close()
		}
	}()
	waitFor(t, "discovered devices", func() bool { return len(reg.ids()) == 2 })
	// Discovery gives "00-00-5E-..", rako.xml "00:00:5E:..": one bridge.
	if got := len(mgr.Bridges()); got != 1 {
		t.Errorf("%d bridges", got)
	}
}

func TestNormMAC(t *testing.T) {
	for _, in := range []string{"00-04-A3-01-02-03", "00:04:a3:01:02:03", " 0004A3010203\r\n"} {
		if got := NormMAC(in); got != "0004a3010203" {
			t.Errorf("NormMAC(%q) = %q", in, got)
		}
	}
}

func TestPlanLights(t *testing.T) {
	ch := func(id int, typ, name string) rako.Channel { return rako.Channel{ID: id, Type: typ, Name: name} }
	plans := planLights([]rako.Channel{
		ch(1, "Default", "Lamp"), ch(2, "Default", "red"), ch(3, "SWITCH", "Fan"),
		ch(4, "Default", " Green "), ch(5, "Default", "Blue"), ch(6, "Default", ""),
	})
	var got []string
	for _, p := range plans {
		got = append(got, fmt.Sprintf("%s:%d:%s:%v", p.endpoint, p.kind, p.label, p.chans))
	}
	want := []string{"c1:0:Lamp:[1]", "colour:2:Colour:[2 4 5 0]", "c3:1:Fan:[3]", "c6:0:Channel 6:[6]"}
	if !slices.Equal(got, want) {
		t.Errorf("plans\n got %v\nwant %v", got, want)
	}

	// Red and Green without Blue are ordinary dimmers.
	plans = planLights([]rako.Channel{ch(1, "", "Red"), ch(2, "", "Green")})
	if len(plans) != 2 || plans[0].kind != kindPlain {
		t.Errorf("incomplete colour group: %+v", plans)
	}
}
