package house

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/wh/v2/bridges"
	"github.com/jimjibone/wh/v2/bridges/services"
	"github.com/jimjibone/wh/v2/types"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/woodhouseio/woodhouse-rako/rako"
)

// actionTimeout bounds one user-initiated command (Client.Send already waits
// 2s, twice).
const actionTimeout = 15 * time.Second

// identifyFor is how long the identify service reports Identifying after an
// IDENT: the bridge flashes the room for a moment and sends no end marker. A
// variable so tests can shorten it.
var identifyFor = 3 * time.Second

// Scene mode values that are not scenes of the room.
const (
	modeOff     = "Off"
	modeCustom  = "Custom"
	modeUnknown = "Unknown"
)

// sender sends commands to a bridge.
type sender interface {
	Send(ctx context.Context, room, ch int, cmd byte, data []byte) error
}

type lightKind int

const (
	kindPlain lightKind = iota
	kindSwitch
	kindColour
)

// lightPlan describes one light endpoint of a room.
type lightPlan struct {
	kind     lightKind
	endpoint string
	label    string
	// chans holds the channel IDs: one for plain and switch lights; R, G, B,
	// W for a colour light, 0 where the room has no such channel (W only).
	chans []int
}

// planLights groups a room's channels into light endpoints. Channels named
// Red, Green and Blue (case-insensitive, trimmed) become one colour light,
// together with a channel named White if there is one; Type "switch" channels
// are on/off; everything else is a dimmer.
func planLights(chs []rako.Channel) []lightPlan {
	find := map[string]int{}
	for _, c := range chs {
		n := strings.ToLower(strings.TrimSpace(c.Name))
		switch n {
		case "red", "green", "blue", "white":
			if _, dup := find[n]; !dup {
				find[n] = c.ID
			}
		}
	}
	colour := find["red"] != 0 && find["green"] != 0 && find["blue"] != 0
	inColour := map[int]bool{}
	if colour {
		for _, id := range find {
			inColour[id] = true
		}
	}
	var plans []lightPlan
	colourDone := false
	for _, c := range chs {
		switch {
		case inColour[c.ID]:
			if colourDone {
				continue
			}
			colourDone = true
			plans = append(plans, lightPlan{
				kind: kindColour, endpoint: "colour", label: "Colour",
				chans: []int{find["red"], find["green"], find["blue"], find["white"]},
			})
		default:
			kind := kindPlain
			if strings.EqualFold(strings.TrimSpace(c.Type), "switch") {
				kind = kindSwitch
			}
			label := strings.TrimSpace(c.Name)
			if label == "" {
				label = "Channel " + strconv.Itoa(c.ID)
			}
			plans = append(plans, lightPlan{kind: kind, endpoint: "c" + strconv.Itoa(c.ID), label: label, chans: []int{c.ID}})
		}
	}
	return plans
}

// roomShape identifies everything about a room that is fixed in the woodhouse
// device when it is built (its endpoints, services and labels). The SDK
// cannot add services to a live device, so a change here means a rebuild.
func roomShape(r rako.Room) string {
	var sb strings.Builder
	for _, p := range planLights(r.Channels) {
		fmt.Fprintf(&sb, "%s/%d/%s/%v;", p.endpoint, p.kind, p.label, p.chans)
	}
	return sb.String()
}

// Room is the woodhouse device of one Rako room.
type Room struct {
	num   int
	id    string
	log   *log.Context
	tx    sender
	dev   *bridges.Device
	shape string

	mode   *services.Mode
	ident  *services.Identify
	lights []*light

	mu         sync.Mutex
	byName     map[string]int // scene mode value -> scene number
	byNum      map[int]string
	identTimer *time.Timer
}

// newRoom builds the device for a room. rs supplies scene names and the
// initial state; tx carries the commands.
func newRoom(bridgeMAC string, cfgRoom rako.Room, rs *rako.RoomState, tx sender) (*Room, error) {
	id, err := bridges.DeviceID("rako", bridgeMAC+"r"+strconv.Itoa(cfgRoom.ID))
	if err != nil {
		return nil, err
	}
	r := &Room{
		num:   cfgRoom.ID,
		id:    id,
		log:   log.NewContext(log.DefaultLogger, id, log.DebugLevel),
		tx:    tx,
		dev:   bridges.NewDevice(id, clientsapi.Device_DEVICE),
		shape: roomShape(cfgRoom),
	}
	r.describe(cfgRoom)
	r.addIdentify()
	r.addMode(rs)
	for _, p := range planLights(cfgRoom.Channels) {
		l := newLight(r, p)
		r.lights = append(r.lights, l)
	}
	r.Update(rs, nil)
	for _, l := range r.lights {
		l.assume()
	}
	return r, nil
}

// ID is the woodhouse device ID.
func (r *Room) ID() string { return r.id }

// Num is the Rako room number.
func (r *Room) Num() int { return r.num }

// Device is the woodhouse device, for registration.
func (r *Room) Device() *bridges.Device { return r.dev }

// Close stops the identify timer and closes the device. It is safe after the
// device was closed by Bridge.RemoveDevice.
func (r *Room) Close() {
	r.mu.Lock()
	if r.identTimer != nil {
		r.identTimer.Stop()
	}
	r.mu.Unlock()
	r.dev.Close()
}

func (r *Room) describe(cfgRoom rako.Room) {
	r.dev.Info.Name.Set(roomTitle(cfgRoom))
	r.dev.Info.Manufacturer.Set("Rako")
	r.dev.Info.Model.Set("Room")
}

func roomTitle(cfgRoom rako.Room) string {
	if t := strings.TrimSpace(cfgRoom.Title); t != "" {
		return t
	}
	return "Room " + strconv.Itoa(cfgRoom.ID)
}

// SetWebURL publishes the address of the bridge's own web interface.
func (r *Room) SetWebURL(host string) { r.dev.Info.WebURL.Set("http://" + host + "/") }

// SetOnline marks the device reachable or not.
func (r *Room) SetOnline(online bool) {
	changed := r.dev.Online.Online.Set(online)
	if online {
		r.dev.Online.LastSeen.Set(time.Now().Truncate(time.Second))
	}
	if changed {
		r.log.Infof("online=%v", online)
	}
}

// send sends one command and returns the bridge's verdict to the caller.
func (r *Room) send(ch int, cmd byte, data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), actionTimeout)
	defer cancel()
	err := r.tx.Send(ctx, r.num, ch, cmd, data)
	if err != nil {
		r.log.Warnf("room %d ch %d cmd 0x%02x: %s", r.num, ch, cmd, err)
	}
	return err
}

func (r *Room) addIdentify() {
	r.ident = services.NewIdentify("")
	r.ident.OnIdentify(func(types.IdentifyIdentifyParams) error {
		if err := r.send(0, rako.CmdIdent, nil); err != nil {
			return err
		}
		r.ident.Identifying.Set(true)
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.identTimer != nil {
			r.identTimer.Stop()
		}
		r.identTimer = time.AfterFunc(identifyFor, func() { r.ident.Identifying.Set(false) })
		return nil
	})
	r.ident.Identifying.Set(false)
	r.dev.Root().AddService(r.ident)
}

// sceneOptions returns the mode values of a room: Off, one per scene 1..N
// (the scene's name, or "Scene N" when it has none or the name would repeat or
// shadow a reserved value), Custom and Unknown.
func sceneOptions(rs *rako.RoomState) (opts []string, byName map[string]int, byNum map[int]string) {
	byName = map[string]int{modeOff: 0}
	byNum = map[int]string{0: modeOff}
	opts = []string{modeOff}
	used := map[string]bool{strings.ToLower(modeOff): true, strings.ToLower(modeCustom): true, strings.ToLower(modeUnknown): true}
	for n := 1; n <= rs.NScenes; n++ {
		name := strings.TrimSpace(rs.SceneNames[n])
		if name == "" || used[strings.ToLower(name)] {
			name = fmt.Sprintf("Scene %d", n)
		}
		if used[strings.ToLower(name)] {
			name = fmt.Sprintf("%s (%d)", name, n)
		}
		used[strings.ToLower(name)] = true
		opts = append(opts, name)
		byName[name] = n
		byNum[n] = name
	}
	return append(opts, modeCustom, modeUnknown), byName, byNum
}

func (r *Room) addMode(rs *rako.RoomState) {
	r.mode = services.NewMode("scene")
	r.mode.SetAlias("Scene")
	r.setSceneOptions(rs)
	r.mode.Value.OnWrite(func(v string) error {
		if v == modeCustom || v == modeUnknown {
			return fmt.Errorf("%q is a state, not a scene that can be selected", v)
		}
		r.mu.Lock()
		n, ok := r.byName[v]
		r.mu.Unlock()
		if !ok {
			return fmt.Errorf("unknown scene %q", v)
		}
		return r.send(0, rako.CmdSetScene, []byte{rako.UseDefaultRate, byte(n)})
	})
	r.dev.Root().AddService(r.mode)
}

// setSceneOptions (re)publishes the scene mode values.
func (r *Room) setSceneOptions(rs *rako.RoomState) {
	opts, byName, byNum := sceneOptions(rs)
	r.mu.Lock()
	r.byName, r.byNum = byName, byNum
	r.mu.Unlock()
	r.mode.Value.SetOptions(opts)
}

// SceneValue is the mode value for a room's scene.
func (r *Room) SceneValue(scene int) string {
	switch scene {
	case rako.SceneCustom:
		return modeCustom
	case rako.SceneUnknown:
		return modeUnknown
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.byNum[scene]; ok {
		return v
	}
	return modeUnknown
}

// Update publishes the room model's state. f is the status frame that
// caused it, if any: a fade up leaves levels unknown but still means "on".
func (r *Room) Update(rs *rako.RoomState, f *rako.StatusFrame) {
	r.mode.Value.Set(r.SceneValue(rs.Scene))
	for _, l := range r.lights {
		l.update(rs, f)
	}
}

// fadeUp reports whether f starts an upward fade that reaches any of chans.
func fadeUp(f *rako.StatusFrame, chans []int) bool {
	if f == nil {
		return false
	}
	up := f.Cmd == rako.CmdFadeUp || (f.Cmd == rako.CmdFade && len(f.Data) > 0 && f.Data[0]&1 == 0)
	if !up {
		return false
	}
	if f.Ch == 0 {
		return true
	}
	for _, c := range chans {
		if c == f.Ch {
			return true
		}
	}
	return false
}

// change is a requested light change.
type change struct {
	on         *bool
	brightness *int64
	color      *clientsapi.ColorValue
}

// light is one light endpoint: a dimmer, a switch or an RGB(W) light.
type light struct {
	room *Room
	plan lightPlan

	onoff *services.OnOff
	lt    *services.Light

	mu sync.Mutex
	// lastLevel is the last non-zero level of a dimmer.
	lastLevel int
	// hue, sat and bri are the last non-zero colour state of a colour light
	// (bri in percent); haveColour says they were seen.
	hue, sat, bri float64
	haveColour    bool
}

func newLight(r *Room, p lightPlan) *light {
	l := &light{room: r, plan: p}
	ep := r.dev.Endpoint(p.endpoint)
	ep.SetLabel(p.label)
	switch p.kind {
	case kindSwitch:
		l.onoff = services.NewOnOff("")
		l.onoff.On.OnWrite(func(on bool) error { return l.setSwitch(on) })
		l.onoff.OnToggle(func() error { return l.setSwitch(!l.onoff.On.Get()) })
		ep.AddService(l.onoff)
	case kindColour:
		l.lt = services.NewLight("", services.LightFeatureBrightness, services.LightFeatureHS)
		l.wire()
		ep.AddService(l.lt)
	default:
		l.lt = services.NewLight("", services.LightFeatureBrightness)
		l.wire()
		ep.AddService(l.lt)
	}
	return l
}

// wire connects the light service's writes and set command. The transition
// parameter is ignored: Rako uses its default fade rate.
func (l *light) wire() {
	l.lt.OnSet(func(p types.LightSetParams) error {
		return l.apply(change{on: p.On, brightness: p.Brightness, color: p.Color})
	})
	l.lt.On.OnWrite(func(on bool) error { return l.apply(change{on: &on}) })
	l.lt.Brightness.OnWrite(func(b int64) error { return l.apply(change{brightness: &b}) })
	if l.lt.Color != nil {
		l.lt.Color.OnWrite(func(hs *clientsapi.ColorHueSat, xy *clientsapi.ColorXY) error {
			return l.apply(change{color: &clientsapi.ColorValue{HueSat: hs, Xy: xy}})
		})
	}
}

func (l *light) setSwitch(on bool) error {
	level := byte(0)
	if on {
		level = 255
	}
	return l.sendLevel(l.plan.chans[0], level)
}

func (l *light) sendLevel(ch int, level byte) error {
	return l.room.send(ch, rako.CmdSetLevel, []byte{rako.UseDefaultRate, level})
}

// apply turns a requested change into SET_LEVEL commands. Nothing is
// published here: the state follows from the bridge's echo.
func (l *light) apply(c change) error {
	if l.plan.kind == kindColour {
		return l.applyColour(c)
	}
	var level byte
	switch {
	case c.on != nil && !*c.on:
		level = 0
	case c.brightness != nil:
		level = pctToLevel(float64(*c.brightness))
	case c.on != nil:
		l.mu.Lock()
		last := l.lastLevel
		l.mu.Unlock()
		level = 255
		if last > 0 {
			level = byte(last)
		}
	default:
		return nil
	}
	return l.sendLevel(l.plan.chans[0], level)
}

func (l *light) applyColour(c change) error {
	if c.color != nil && c.color.GetHueSat() == nil {
		return errors.New("only hue/saturation colours are supported")
	}
	if c.on == nil && c.brightness == nil && c.color == nil {
		return nil
	}
	l.mu.Lock()
	hue, sat, bri := l.hue, l.sat, l.bri
	have := l.haveColour
	l.mu.Unlock()
	if !have {
		hue, sat, bri = 0, 0, 100 // white at full brightness
	}
	if c.color != nil {
		hue, sat = c.color.HueSat.GetHue(), c.color.HueSat.GetSat()
	}
	if c.brightness != nil {
		bri = float64(*c.brightness)
	}
	var r, g, b, w byte
	if !(c.on != nil && !*c.on) {
		r, g, b, w = HSBToRGBW(hue, sat, bri)
	}
	return l.sendRGBW(r, g, b, w)
}

// sendRGBW sets the channels one at a time in W, R, G, B order, as the Rako
// app does, stopping at the first failure. A room without a white channel
// gets the white folded into R, G and B.
func (l *light) sendRGBW(r, g, b, w byte) error {
	ids := l.plan.chans
	if ids[3] == 0 && w > 0 {
		r, g, b = addSat(r, w), addSat(g, w), addSat(b, w)
		w = 0
	}
	steps := []struct {
		ch    int
		level byte
	}{{ids[3], w}, {ids[0], r}, {ids[1], g}, {ids[2], b}}
	for _, s := range steps {
		if s.ch == 0 {
			continue
		}
		if err := l.sendLevel(s.ch, s.level); err != nil {
			return err
		}
	}
	return nil
}

func addSat(a, b byte) byte {
	if s := int(a) + int(b); s < 255 {
		return byte(s)
	}
	return 255
}

// update publishes the room model's levels for this light.
func (l *light) update(rs *rako.RoomState, f *rako.StatusFrame) {
	levels := make([]int, len(l.plan.chans))
	known := true
	for i, id := range l.plan.chans {
		if id == 0 {
			continue // absent white channel
		}
		c := rs.Channel(id)
		if c == nil || c.Level == rako.LevelUnknown {
			known = false
			continue
		}
		levels[i] = c.Level
	}
	if !known {
		// Level unknown (after a fade): leave brightness and colour as they
		// are. A fade up still means the light is on; a fade down says
		// nothing certain about the end state.
		if fadeUp(f, l.plan.chans) {
			l.setOn(true)
		}
		return
	}
	switch l.plan.kind {
	case kindSwitch:
		l.onoff.On.Set(levels[0] > 0)
	case kindPlain:
		l.lt.On.Set(levels[0] > 0)
		l.lt.Brightness.Set(levelToPct(levels[0]))
		if levels[0] > 0 {
			l.mu.Lock()
			l.lastLevel = levels[0]
			l.mu.Unlock()
		}
	case kindColour:
		hue, sat, bri := RGBWToHSB(byte(levels[0]), byte(levels[1]), byte(levels[2]), byte(levels[3]))
		l.lt.On.Set(bri > 0)
		l.lt.Brightness.Set(int64(bri + 0.5))
		if bri > 0 {
			l.lt.Color.SetHueSat(hue, sat)
			l.mu.Lock()
			l.hue, l.sat, l.bri, l.haveColour = hue, sat, bri, true
			l.mu.Unlock()
		}
	}
}

// assume publishes off (0%, white for colour lights) for any attribute that
// has no value yet, so the UI can show and use the controls before the
// bridge reports anything. Values already known are left alone, and the first
// real state replaces the assumption.
func (l *light) assume() {
	assumed := false
	if l.onoff != nil {
		if !l.onoff.On.IsSet() {
			l.onoff.On.Set(false)
			assumed = true
		}
	} else {
		if !l.lt.On.IsSet() {
			l.lt.On.Set(false)
			assumed = true
		}
		if !l.lt.Brightness.IsSet() {
			l.lt.Brightness.Set(0)
			assumed = true
		}
		if l.lt.Color != nil && !l.lt.Color.IsSet() {
			l.lt.Color.SetHueSat(0, 0)
			assumed = true
		}
	}
	if assumed {
		l.room.log.Debugf("%s: state unknown, assuming off", l.plan.endpoint)
	}
}

func (l *light) setOn(on bool) {
	if l.onoff != nil {
		l.onoff.On.Set(on)
		return
	}
	l.lt.On.Set(on)
}
