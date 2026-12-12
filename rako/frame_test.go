package rako

import (
	"encoding/hex"
	"strings"
	"testing"
)

func mustHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDecodeStatus(t *testing.T) {
	for in, want := range map[string]string{
		"5307000d00310001c1":       "room=13 ch=0 SET_SCENE scene=1 flags=0x00",
		"5305000d000fe4":           "room=13 ch=0 STOP",
		"530A000500310104000000C5": "room=5 ch=0 SET_SCENE scene=4 flags=0x01", // Rako doc example
		"530500090005f2":           "room=9 ch=0 SC3 scene=3",
		"53070009030c3a3a74":       "room=9 ch=3 LEVEL_SET level= 23%",
		"530500090002f5":           "room=9 ch=0 FADE_DOWN",
	} {
		if got := DecodeStatus(mustHex(t, in)); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
	if got := DecodeStatus(mustHex(t, "5305000d000fe5")); !strings.Contains(got, "CRC-MISMATCH") {
		t.Errorf("bad crc not flagged: %q", got)
	}
}

// Examples from "Accessing the Rako Bridge" Rev 2.2.2.
func TestBuildRequestDocExamples(t *testing.T) {
	for _, tc := range []struct {
		room, ch int
		cmd      byte
		data     []byte
		want     string
	}{
		{7, 0, CmdFadeUp, nil, "520500070001f3"},
		{7, 0, CmdSetScene, []byte{0x01, 0x05}, "5207000700310105bb"},
		{277, 1, CmdLevelSet, []byte{0x01, 0xa3}, "52070115010c01a332"},
		{4, 0, CmdSetScene, []byte{0x01, 0x05}, "5207000400310105be"},
		{15, 0, CmdSetLevel, []byte{0x01, 0x7f, 0x00}, "5208000f0034017f0035"},
	} {
		b := BuildRequest(tc.room, tc.ch, tc.cmd, tc.data)
		if got := hex.EncodeToString(b); got != tc.want {
			t.Errorf("room %d cmd 0x%02x: got %s want %s", tc.room, tc.cmd, got, tc.want)
		}
		r, err := ParseRequest(b)
		if err != nil || r.Room != tc.room || r.Ch != tc.ch || r.Cmd != tc.cmd || hex.EncodeToString(r.Data) != hex.EncodeToString(tc.data) {
			t.Errorf("ParseRequest(%s) = %+v, %v", tc.want, r, err)
		}
	}
	bad := BuildRequest(7, 0, CmdFadeUp, nil)
	bad[len(bad)-1]++
	if _, err := ParseRequest(bad); err == nil {
		t.Error("bad checksum accepted")
	}
}

func TestCacheReply(t *testing.T) {
	var c CacheReply
	c.ParseDatagram(mustHex(t, "580480090100007b550000000000000000000000000004800902000000000000000000000000000000000004800903000000000000000000000000000000000004800904000000000000000000000000000000000004800905431900000000000000000000000000000004800d01ffbf7f3f00000000000000000000000000f6"))
	c.ParseDatagram(mustHex(t, "4305040d0009e1"))
	c.ParseDatagram(mustHex(t, "58ff0008f9"))
	if len(c.Problems) > 0 {
		t.Fatalf("problems: %v", c.Problems)
	}
	if !c.GotEOF || len(c.Levels) != 6 {
		t.Fatalf("eof=%v levels=%d", c.GotEOF, len(c.Levels))
	}
	if lv := c.Levels[ChanKey{13, 1}]; lv[0] != 0xff || lv[3] != 0x3f {
		t.Errorf("room 13 ch 1 levels %x", lv)
	}
	if c.Scenes[13] != 1 || c.Scenes[9] != 0 {
		t.Errorf("scenes %v", c.Scenes)
	}
	s, err := ParseScenesHTM("040D0009")
	if err != nil || s[13] != 1 || s[9] != 0 {
		t.Errorf("scenes.htm %v %v", s, err)
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC><dbVersion>7</dbVersion></info>
<rooms><Room id="9"><Title>Living Room</Title><Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55</Levels></Channel></Room></rooms></rako>`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Info.HostMAC != "00:00:5E:00:53:01" || cfg.Info.DBVersion != "7" || len(cfg.Rooms) != 1 {
		t.Fatalf("%+v", cfg)
	}
	if lv := cfg.Rooms[0].Channels[0].StoredLevels(); len(lv) != 4 || lv[2] != 0x7b {
		t.Errorf("levels %x", lv)
	}
}
