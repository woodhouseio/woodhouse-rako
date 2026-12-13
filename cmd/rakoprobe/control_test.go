package main

import (
	"testing"

	"github.com/woodhouseio/woodhouse-rako/rako"
)

const testXML = `<?xml version="1.0" encoding="UTF-8"?>
<rako><info><version>2.4.4 RTC</version><hostName>EXAMPLEBRIDGE</hostName></info>
<rooms>
<Room id="9"><Type>Lights</Type><Title>Living Room</Title>
 <Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55000000000000000000000000</Levels></Channel>
 <Channel id="2"><type>Slider</type><Name>Red</Name><Levels>00000000000000000000000000000000</Levels></Channel>
 <Channel id="5"><type>Slider</type><Name>White</Name><Levels>43190000000000000000000000000000</Levels></Channel>
</Room>
</rooms></rako>`

func newTestState(t *testing.T) *rako.BridgeState {
	t.Helper()
	cfg, err := rako.ParseConfig([]byte(testXML))
	if err != nil {
		t.Fatal(err)
	}
	return rako.NewBridgeState(cfg, map[int]int{9: 0}, nil)
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]byte{"0": 0, "255": 255, "128": 128, "100%": 255, "50%": 128, "0%": 0, "26%": 66} {
		got, err := parseLevel(in)
		if err != nil || got != want {
			t.Errorf("%s: got %d %v want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"256", "-1", "101%", "abc", ""} {
		if _, err := parseLevel(bad); err == nil {
			t.Errorf("%q: expected error", bad)
		}
	}
}

func TestControlAction(t *testing.T) {
	base := controlFlags{room: 9, scene: -1}
	if _, err := base.action(); err == nil {
		t.Error("no action should error")
	}
	two := base
	two.off, two.ident = true, true
	if _, err := two.action(); err == nil {
		t.Error("two actions should error")
	}
	sc := base
	sc.scene = 3
	a, err := sc.action()
	if err != nil || a.cmd != rako.CmdSetScene || a.data[1] != 3 || a.query != "sc=3" {
		t.Errorf("scene action %+v %v", a, err)
	}
	lv := base
	lv.level = "50%"
	a, err = lv.action()
	if err != nil || a.cmd != rako.CmdSetLevel || a.data[1] != 128 || a.query != "lev=128" {
		t.Errorf("level action %+v %v", a, err)
	}
	big := base
	big.scene = 17
	if _, err := big.action(); err == nil {
		t.Error("scene 17 should error")
	}
}

func TestRGBWSteps(t *testing.T) {
	room := newTestState(t).Rooms[9] // has Red ch2 and White ch5, no Green/Blue
	c := controlFlags{room: 9, scene: -1, rgbw: "60%,12%,30%,0"}
	if _, err := c.steps(room); err == nil {
		t.Error("missing Green/Blue channels should error")
	}
	room.Channels = append(room.Channels, &rako.ChanState{ID: 3, Name: "Green"}, &rako.ChanState{ID: 4, Name: "blue "})
	steps, err := c.steps(room)
	if err != nil {
		t.Fatal(err)
	}
	// W, R, G, B order with levels from the R,G,B,W argument.
	want := []struct {
		ch int
		lv byte
	}{{5, 0}, {2, 153}, {3, 31}, {4, 77}}
	if len(steps) != 4 {
		t.Fatalf("got %d steps", len(steps))
	}
	for i, w := range want {
		s := steps[i]
		if s.ch != w.ch || s.act.cmd != rako.CmdSetLevel || s.act.data[1] != w.lv {
			t.Errorf("step %d: ch %d level %d, want ch %d level %d", i, s.ch, s.act.data[1], w.ch, w.lv)
		}
	}

	explicit := controlFlags{room: 9, scene: -1, rgbw: "1,2,3,4", rgbwCh: "12,13,14,15"}
	steps, err = explicit.steps(nil)
	if err != nil || steps[0].ch != 15 || steps[1].ch != 12 || steps[0].act.data[1] != 4 {
		t.Errorf("explicit channels: %+v %v", steps, err)
	}

	for _, bad := range []controlFlags{
		{room: 9, scene: -1, rgbw: "1,2,3"},                    // 3 values
		{room: 9, scene: -1, rgbw: "1,2,3,300"},                // out of range
		{room: 9, scene: -1, rgbw: "1,2,3,4", ch: 2},           // -ch with -rgbw
		{room: 9, scene: -1, rgbw: "1,2,3,4", off: true},       // two actions
		{room: 9, scene: -1, rgbw: "1,2,3,4", rgbwCh: "1,2,3"}, // 3 channels
	} {
		if _, err := bad.steps(room); err == nil {
			t.Errorf("%+v: expected error", bad)
		}
	}
}
