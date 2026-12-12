package rako

import (
	"slices"
	"testing"
	"time"
)

const testXML = `<?xml version="1.0" encoding="UTF-8"?>
<rako><info><version>2.4.4 RTC</version><hostName>EXAMPLEBRIDGE</hostName></info>
<rooms>
<Room id="9"><Type>Lights</Type><Title>Living Room</Title>
 <Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55000000000000000000000000</Levels></Channel>
 <Channel id="2"><type>Slider</type><Name>Red</Name><Levels>00000000000000000000000000000000</Levels></Channel>
 <Channel id="5"><type>Slider</type><Name>White</Name><Levels>43190000000000000000000000000000</Levels></Channel>
</Room>
<Room id="13"><Type>Lights</Type><Title>Front Garden</Title>
 <Channel id="1"><type>switch</type><Name>Lights</Name><Levels>FFBF7F3F000000000000000000000000</Levels></Channel>
</Room>
</rooms></rako>`

func newTestState(t *testing.T) *BridgeState {
	t.Helper()
	cfg, err := ParseConfig([]byte(testXML))
	if err != nil {
		t.Fatal(err)
	}
	return NewBridgeState(cfg, map[int]int{9: 0}, nil)
}

func levels(r *RoomState) []int {
	var out []int
	for _, c := range r.Channels {
		out = append(out, c.Level)
	}
	return out
}

func TestStateApply(t *testing.T) {
	st := newTestState(t)
	if r := st.Rooms[13]; r.Scene != SceneUnknown || r.Channels[0].Level != LevelUnknown || r.SceneChange {
		t.Fatalf("room 13 not in cache should be unknown: %s", r.Summary())
	}
	if !st.Rooms[9].SceneChange {
		t.Fatal("room 9 from scene cache should count as a scene")
	}
	u := LevelUnknown
	steps := []struct {
		frame    string
		room     int
		scene    int
		levels   []int
		changed  []int // channel IDs
		sceneChg bool  // scene value changed
		isScene  bool  // SceneChange afterwards
	}{
		{"530500090003f4", 9, 1, []int{0, 0, 0x43}, []int{5}, true, true},                // SC1
		{"530500090001f6", 9, SceneUnknown, []int{u, u, u}, []int{1, 2, 5}, true, false}, // FADE_UP
		{"53050009000fe8", 9, SceneUnknown, []int{u, u, u}, nil, false, false},           // STOP
		{"530500090005f2", 9, 3, []int{0x7b, 0, 0}, []int{1, 2, 5}, true, true},          // SC3
		{"53070009020c434363", 9, SceneCustom, []int{0x7b, 0x43, 0}, []int{2}, true, false},
		{"53070009050c6e6e0a", 9, SceneCustom, []int{0x7b, 0x43, 0x6e}, []int{5}, false, false},
		{"53070009040c0000e7", 9, SceneCustom, []int{0x7b, 0x43, 0x6e}, nil, false, false}, // ch4 not configured in test XML
		{"530500090000f7", 9, 0, []int{0, 0, 0}, []int{1, 2, 5}, true, true},               // OFF
		{"5307000d00310001c1", 13, 1, []int{0xff}, []int{1}, true, true},                   // SET_SCENE 1
		{"5307000d00310000c2", 13, 0, []int{0}, []int{1}, true, true},                      // SET_SCENE 0
		{"5305000d0003ef", 13, 0, []int{0}, nil, false, true},                              // bad CRC ignored
	}
	for _, s := range steps {
		f, err := ParseStatus(mustHex(t, s.frame))
		if err != nil {
			t.Fatal(s.frame, err)
		}
		r, ch := st.Apply(f)
		if r == nil {
			r = st.Rooms[s.room]
		}
		if r.ID != s.room || r.Scene != s.scene || !slices.Equal(levels(r), s.levels) ||
			!slices.Equal(ch.Channels, s.changed) || ch.Scene != s.sceneChg || r.SceneChange != s.isScene {
			t.Errorf("%s: got %s change=%+v sceneChange=%v; want scene %d levels %v channels %v scene=%v sceneChange=%v",
				s.frame, r.Summary(), ch, r.SceneChange, s.scene, s.levels, s.changed, s.sceneChg, s.isScene)
		}
	}
}

func TestStateSingleChannelScene(t *testing.T) {
	st := newTestState(t)
	// SC3 on channel 1 only: that channel takes its stored level, room custom.
	f := StatusFrame{Room: 9, Ch: 1, Cmd: CmdSC1 + 2, CRCOK: true}
	r, ch := st.Apply(f)
	if r.Scene != SceneCustom || r.SceneChange || !slices.Equal(ch.Channels, []int{1}) || r.Channels[0].Level != 0x7b {
		t.Errorf("%s %+v", r.Summary(), ch)
	}
}

func TestStateStore(t *testing.T) {
	st := newTestState(t)
	r, ch := st.Apply(StatusFrame{Room: 9, Cmd: CmdStore, CRCOK: true})
	if !st.StaleStored || ch.Any() || r == nil {
		t.Errorf("stale=%v change=%+v", st.StaleStored, ch)
	}
}

func TestDedup(t *testing.T) {
	d := NewDedup(2 * time.Second)
	t0 := time.Unix(0, 0)
	p := mustHex(t, "53050009000fe8")
	if dup, _ := d.IsDup(t0, "bridge", p); dup {
		t.Fatal("first frame flagged as dup")
	}
	if dup, _ := d.IsDup(t0.Add(500*time.Millisecond), "bridge", p); dup {
		t.Fatal("same-source repeat flagged as dup")
	}
	if dup, from := d.IsDup(t0.Add(time.Second), "app", p); !dup || from != "bridge" {
		t.Fatal("app copy not flagged as dup")
	}
	if dup, _ := d.IsDup(t0.Add(1200*time.Millisecond), "app", p); !dup {
		t.Fatal("second app copy should match the second bridge frame")
	}
	if dup, _ := d.IsDup(t0.Add(1300*time.Millisecond), "app", p); dup {
		t.Fatal("third app copy has no bridge frame left to match")
	}
	if dup, _ := d.IsDup(t0.Add(10*time.Second), "bridge", p); dup {
		t.Fatal("frame outside window flagged as dup")
	}
}
