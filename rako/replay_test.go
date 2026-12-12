package rako

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// siteXML matches the shape of the installation the capture was taken on,
// with a fictional bridge name.
const siteXML = `<?xml version="1.0" encoding="UTF-8"?>
<rako><info><version>2.4.4 RTC</version><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC></info>
<rooms>
<Room id="9"><Type>Lights</Type><Title>Living Room</Title>
 <Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55000000000000000000000000</Levels></Channel>
 <Channel id="2"><type>Slider</type><Name>Red</Name><Levels>00000000000000000000000000000000</Levels></Channel>
 <Channel id="3"><type>Slider</type><Name>Green</Name><Levels>00000000000000000000000000000000</Levels></Channel>
 <Channel id="4"><type>Slider</type><Name>Blue</Name><Levels>00000000000000000000000000000000</Levels></Channel>
 <Channel id="5"><type>Slider</type><Name>White</Name><Levels>43190000000000000000000000000000</Levels></Channel>
</Room>
<Room id="13"><Type>Lights</Type><Title>Front Garden</Title>
 <Channel id="1"><type>switch</type><Name>Lights</Name><Levels>FFBF7F3F000000000000000000000000</Levels></Channel>
</Room>
</rooms></rako>`

// TestReplayCapture replays an hour of real status frames (testdata holds
// only time since the first frame, sender role and hex) through dedup and the
// state model.
func TestReplayCapture(t *testing.T) {
	f, err := os.Open("testdata/capture-1h.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	cfg, err := ParseConfig([]byte(siteXML))
	if err != nil {
		t.Fatal(err)
	}
	// Initial scene cache: room 13 scene 1, room 9 not cached.
	st := NewBridgeState(cfg, map[int]int{13: 1}, nil)
	if r := st.Rooms[9]; r.Scene != SceneUnknown || r.SceneChange {
		t.Fatalf("room 9 should start unknown: %s", r.Summary())
	}

	dd := NewDedup(2 * time.Second)
	var total, dropped, applied int
	var appFrames, bridgeFrames int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 3 {
			t.Fatalf("bad line %q", sc.Text())
		}
		at, err := time.Parse("2006-01-02 15:04:05", "2000-01-01 "+fields[0])
		if err != nil {
			t.Fatal(err)
		}
		switch fields[1] {
		case "app":
			appFrames++
		case "bridge":
			bridgeFrames++
		default:
			t.Fatalf("bad sender %q", fields[1])
		}
		raw := mustHex(t, fields[2])
		fr, err := ParseStatus(raw)
		if err != nil || !fr.CRCOK {
			t.Fatalf("%s: %v crc=%v", sc.Text(), err, fr.CRCOK)
		}
		total++
		if dup, _ := dd.IsDup(at, fields[1], raw); dup {
			dropped++
			continue
		}
		applied++
		st.Apply(fr)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	if total != 246 || appFrames != 118 || bridgeFrames != 128 {
		t.Errorf("capture has %d frames (%d app, %d bridge)", total, appFrames, bridgeFrames)
	}
	// Every bridge frame is delivered; an app copy is dropped unless the
	// bridge copy was lost (3 such frames in this capture).
	if dropped != 115 || applied != 131 {
		t.Errorf("dropped %d applied %d, want 115 and 131", dropped, applied)
	}

	// Room 9 ended with SC1 at 18:17:16: stored level of scene 1 per channel.
	r9 := st.Rooms[9]
	if r9.Scene != 1 || !r9.SceneChange || !slices.Equal(levels(r9), []int{0x00, 0, 0, 0, 0x43}) {
		t.Errorf("room 9: %s %v", r9.Summary(), levels(r9))
	}
	// Room 13 ended with SET_SCENE 0 at 19:05:33.
	r13 := st.Rooms[13]
	if r13.Scene != 0 || !r13.SceneChange || !slices.Equal(levels(r13), []int{0}) {
		t.Errorf("room 13: %s %v", r13.Summary(), levels(r13))
	}
}
