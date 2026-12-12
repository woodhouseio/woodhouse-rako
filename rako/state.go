package rako

import (
	"fmt"
	"sort"
	"strings"
)

// Scene values besides 0..16.
const (
	SceneUnknown = -1 // not in scene cache, or after a room-wide fade
	SceneCustom  = -2 // levels set individually since the last scene
)

// LevelUnknown marks a channel whose level cannot be known (after a fade).
const LevelUnknown = -1

// ChanState is the modelled state of one channel.
type ChanState struct {
	ID     int
	Name   string
	Type   string
	Stored []byte // stored level per scene, index 0 = scene 1
	Level  int    // 0..255 or LevelUnknown
}

// RoomState is the modelled state of one room.
type RoomState struct {
	ID         int
	Title      string
	Type       string
	Mode       string
	SceneNames map[int]string
	NScenes    int
	Scene      int // 0..16, SceneUnknown or SceneCustom
	// SceneChange is true when the last known change was a scene selection
	// (or the room came from the scene cache). Only then does the bridge's
	// scene cache describe the room: a level change does not update it.
	SceneChange bool
	Channels    []*ChanState
}

// BridgeState is a best-effort model of a Bridge installation. A Bridge
// cannot report live levels, so levels are derived from the active scene's
// stored levels and updated from 'S' broadcasts. Not safe for concurrent use.
type BridgeState struct {
	Name, Version, Build string
	LevelSrc             string
	Rooms                map[int]*RoomState
	StaleStored          bool // a STORE was seen; stored levels need re-reading
}

// Change describes what an applied frame altered.
type Change struct {
	Channels []int // IDs of channels whose level changed
	Scene    bool  // the room's scene value changed
}

// Any reports whether anything changed.
func (c Change) Any() bool { return c.Scene || len(c.Channels) > 0 }

// NewBridgeState builds the model from the config, the scene cache (room ->
// scene, may be nil) and the UDP level cache (may be nil).
func NewBridgeState(cfg *Config, scenes map[int]int, udp *CacheReply) *BridgeState {
	b := &BridgeState{
		Name:     strings.TrimSpace(cfg.Info.HostName),
		Version:  cfg.Info.Version,
		Build:    cfg.Info.BuildDate,
		LevelSrc: "rako.xml",
		Rooms:    map[int]*RoomState{},
	}
	if udp != nil && len(udp.Levels) > 0 {
		b.LevelSrc = "UDP level cache"
	}
	for _, xr := range cfg.Rooms {
		r := &RoomState{
			ID:         xr.ID,
			Title:      xr.Title,
			Type:       xr.Type,
			Mode:       xr.Mode,
			SceneNames: map[int]string{},
			NScenes:    4, // default 4+OFF when no mode/scenes are configured
			Scene:      SceneUnknown,
		}
		for _, s := range xr.Scenes {
			r.SceneNames[s.ID] = s.Name
			r.NScenes = max(r.NScenes, s.ID)
		}
		for _, xc := range xr.Channels {
			c := &ChanState{ID: xc.ID, Name: xc.Name, Type: xc.Type, Stored: xc.StoredLevels(), Level: LevelUnknown}
			if udp != nil {
				if v, ok := udp.Levels[ChanKey{xr.ID, xc.ID}]; ok {
					c.Stored = v
				}
			}
			r.Channels = append(r.Channels, c)
		}
		if s, ok := scenes[xr.ID]; ok {
			r.SetScene(s)
		}
		b.Rooms[xr.ID] = r
	}
	return b
}

// SceneLevel returns the stored level for scene n, or LevelUnknown.
func (c *ChanState) SceneLevel(n int) int {
	switch {
	case n == 0:
		return 0
	case n >= 1 && n-1 < len(c.Stored):
		return int(c.Stored[n-1])
	}
	return LevelUnknown
}

// SetScene selects scene n for the whole room: every channel takes its stored
// level for that scene.
func (r *RoomState) SetScene(n int) {
	r.Scene = n
	r.SceneChange = true
	for _, c := range r.Channels {
		c.Level = c.SceneLevel(n)
	}
}

// Channel returns the channel with the given ID, or nil.
func (r *RoomState) Channel(id int) *ChanState {
	for _, c := range r.Channels {
		if c.ID == id {
			return c
		}
	}
	return nil
}

// Apply updates the model from a status frame. It returns the affected room
// (nil for an unknown room or a bad CRC) and what changed.
func (b *BridgeState) Apply(f StatusFrame) (*RoomState, Change) {
	r := b.Rooms[f.Room]
	if r == nil || !f.CRCOK {
		return nil, Change{}
	}
	oldScene := r.Scene
	old := make([]int, len(r.Channels))
	for i, c := range r.Channels {
		old[i] = c.Level
	}

	// Channel 0 addresses every channel in the room.
	targets := r.Channels
	if f.Ch != 0 {
		c := r.Channel(f.Ch)
		if c == nil {
			return r, Change{}
		}
		targets = []*ChanState{c}
	}

	if n, ok := f.Scene(); ok {
		if f.Ch == 0 {
			r.SetScene(n)
		} else {
			targets[0].Level = targets[0].SceneLevel(n)
			r.Scene = SceneCustom
			r.SceneChange = false
		}
	} else if lv, ok := f.Level(); ok {
		for _, c := range targets {
			c.Level = int(lv)
		}
		r.Scene = SceneCustom
		r.SceneChange = false
	} else if f.IsFade() {
		for _, c := range targets {
			c.Level = LevelUnknown
		}
		if f.Ch == 0 {
			r.Scene = SceneUnknown // the bridge also drops the scene cache entry
		} else {
			r.Scene = SceneCustom
		}
		r.SceneChange = false
	} else if f.Cmd == CmdStore {
		b.StaleStored = true
	}

	ch := Change{Scene: r.Scene != oldScene}
	for i, c := range r.Channels {
		if c.Level != old[i] {
			ch.Channels = append(ch.Channels, c.ID)
		}
	}
	return r, ch
}

// SceneName names a scene value of this room.
func (r *RoomState) SceneName(n int) string {
	switch n {
	case SceneUnknown:
		return "unknown"
	case SceneCustom:
		return "custom"
	case 0:
		return "Off"
	}
	if v := r.SceneNames[n]; v != "" {
		return v
	}
	return fmt.Sprintf("Scene %d", n)
}

// LevelString formats a channel level, "?" when unknown.
func LevelString(l int) string {
	if l == LevelUnknown {
		return "   ?"
	}
	return Pct(byte(l))
}

// Summary is a one-line room state used for logging.
func (r *RoomState) Summary() string {
	var parts []string
	for _, c := range r.Channels {
		parts = append(parts, fmt.Sprintf("%s %s", c.Name, strings.TrimSpace(LevelString(c.Level))))
	}
	return fmt.Sprintf("Room %d %q: scene %s | %s", r.ID, r.Title, r.SceneName(r.Scene), strings.Join(parts, ", "))
}

// SortedRooms returns the rooms ordered by ID.
func (b *BridgeState) SortedRooms() []*RoomState {
	var out []*RoomState
	for _, r := range b.Rooms {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
