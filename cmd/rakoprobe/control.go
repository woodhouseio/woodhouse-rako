package main

// Control commands. Nothing here runs unless a control flag is given.
//
// UDP (default): 'R' len roomHi roomLo ch cmd data... crc, sent to port 9761.
// crc = 256 - sum(bytes after 'R', including len). The bridge replies "AOK" or
// "AERROR" to the source port and broadcasts the matching 'S' status frame.
// Verified against the four examples in "Accessing the Rako Bridge" Rev 2.2.2.
//
// HTTP (-via http): GET /rako.cgi?room=&ch=&sc=|lev=|com=, returns "Success!"
// when the bridge accepted the message (not that the circuit received it).

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/woodhouseio/woodhouse-rako/rako"
)

type controlFlags struct {
	room, ch int
	scene    int
	off      bool
	level    string
	ident    bool
	rgbw     string
	rgbwCh   string
	via      string
	dryRun   bool
	after    time.Duration
	force    bool
	allRooms bool
}

func (c *controlFlags) register() {
	flag.IntVar(&c.room, "room", -1, "control: target room (required for control)")
	flag.IntVar(&c.ch, "ch", 0, "control: target channel, 0 = all channels in the room")
	flag.IntVar(&c.scene, "scene", -1, "control: set scene 0-16 (0 = off)")
	flag.BoolVar(&c.off, "off", false, "control: turn off (scene 0)")
	flag.StringVar(&c.level, "level", "", "control: set level, 0-255 or a percentage like 50%")
	flag.BoolVar(&c.ident, "ident", false, "control: flash the circuit (IDENT)")
	flag.StringVar(&c.rgbw, "rgbw", "", "control: set R,G,B,W channel levels, each 0-255 or N%, e.g. 60%,0,30%,0")
	flag.StringVar(&c.rgbwCh, "rgbwch", "", "control: R,G,B,W channel numbers for -rgbw (default: channels named Red, Green, Blue, White)")
	flag.StringVar(&c.via, "via", "udp", "control: transport, udp or http")
	flag.BoolVar(&c.dryRun, "dryrun", false, "control: print what would be sent, send nothing")
	flag.DurationVar(&c.after, "after", 3*time.Second, "control: how long to watch for the reply and status broadcasts")
	flag.BoolVar(&c.force, "force", false, "control: skip checks against the bridge's room/channel/scene config")
	flag.BoolVar(&c.allRooms, "allrooms", false, "control: allow room 0 (whole house)")
}

func (c controlFlags) active() bool {
	return c.scene >= 0 || c.off || c.level != "" || c.ident || c.rgbw != ""
}

type action struct {
	desc  string
	cmd   byte
	data  []byte
	query string // rako.cgi parameter
	scene int    // -1 if not a scene action
}

// step is one command to one channel.
type step struct {
	ch  int
	act action
}

const useDefaultRate = rako.UseDefaultRate

func levelAction(v byte) action {
	return action{fmt.Sprintf("level %d (%s)", v, strings.TrimSpace(rako.Pct(v))), rako.CmdSetLevel, []byte{useDefaultRate, v},
		fmt.Sprintf("lev=%d", v), -1}
}

var errOneAction = errors.New("give exactly one of -scene, -off, -level, -ident, -rgbw")

func (c controlFlags) actionCount() int {
	n := 0
	for _, set := range []bool{c.scene >= 0, c.off, c.level != "", c.ident, c.rgbw != ""} {
		if set {
			n++
		}
	}
	return n
}

// action returns the single-channel action. Not valid for -rgbw; use steps.
func (c controlFlags) action() (action, error) {
	if c.actionCount() != 1 {
		return action{}, errOneAction
	}
	switch {
	case c.off:
		return action{"off (scene 0)", rako.CmdSetScene, []byte{useDefaultRate, 0}, "sc=0", 0}, nil
	case c.scene >= 0:
		if c.scene > 16 {
			return action{}, fmt.Errorf("scene %d out of range 0-16", c.scene)
		}
		return action{fmt.Sprintf("scene %d", c.scene), rako.CmdSetScene, []byte{useDefaultRate, byte(c.scene)},
			fmt.Sprintf("sc=%d", c.scene), c.scene}, nil
	case c.level != "":
		v, err := parseLevel(c.level)
		if err != nil {
			return action{}, err
		}
		return levelAction(v), nil
	case c.ident:
		return action{"ident", rako.CmdIdent, nil, "com=8", -1}, nil
	}
	return action{}, errors.New("-rgbw is a multi-channel action")
}

// steps expands the flags into per-channel commands. room may be nil when
// the bridge config is unavailable (only with -force and explicit -rgbwch).
func (c controlFlags) steps(room *rako.RoomState) ([]step, error) {
	if c.actionCount() != 1 {
		return nil, errOneAction
	}
	if c.rgbw == "" {
		a, err := c.action()
		if err != nil {
			return nil, err
		}
		return []step{{c.ch, a}}, nil
	}
	if c.ch != 0 {
		return nil, errors.New("-ch cannot be combined with -rgbw; use -rgbwch")
	}
	parts := strings.Split(c.rgbw, ",")
	if len(parts) != 4 {
		return nil, fmt.Errorf("-rgbw wants 4 values R,G,B,W, got %q", c.rgbw)
	}
	var lv [4]byte
	for i, p := range parts {
		v, err := parseLevel(p)
		if err != nil {
			return nil, fmt.Errorf("-rgbw value %d: %w", i+1, err)
		}
		lv[i] = v
	}
	chs, err := c.rgbwChannels(room)
	if err != nil {
		return nil, err
	}
	// White first, then R, G, B: the order the Rako app's colour wheel uses.
	var out []step
	for _, i := range []int{3, 0, 1, 2} {
		out = append(out, step{chs[i], levelAction(lv[i])})
	}
	return out, nil
}

func (c controlFlags) rgbwChannels(room *rako.RoomState) ([4]int, error) {
	var chs [4]int
	if c.rgbwCh != "" {
		parts := strings.Split(c.rgbwCh, ",")
		if len(parts) != 4 {
			return chs, fmt.Errorf("-rgbwch wants 4 channel numbers, got %q", c.rgbwCh)
		}
		for i, p := range parts {
			v, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || v < 1 || v > 255 {
				return chs, fmt.Errorf("-rgbwch: bad channel %q", p)
			}
			chs[i] = v
		}
		return chs, nil
	}
	if room == nil {
		return chs, errors.New("no bridge config to find Red/Green/Blue/White channels; pass -rgbwch")
	}
	for i, name := range []string{"red", "green", "blue", "white"} {
		for _, ch := range room.Channels {
			if strings.EqualFold(strings.TrimSpace(ch.Name), name) {
				chs[i] = ch.ID
				break
			}
		}
		if chs[i] == 0 {
			return chs, fmt.Errorf("room %d has no channel named %q; pass -rgbwch", room.ID, name)
		}
	}
	return chs, nil
}

// parseLevel accepts 0-255 or a percentage such as "50%".
func parseLevel(s string) (byte, error) {
	s = strings.TrimSpace(s)
	if p, ok := strings.CutSuffix(s, "%"); ok {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || f < 0 || f > 100 {
			return 0, fmt.Errorf("bad percentage %q", s)
		}
		return byte(f*255/100 + 0.5), nil
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 || v > 255 {
		return 0, fmt.Errorf("bad level %q, want 0-255 or N%%", s)
	}
	return byte(v), nil
}

func runControl(host string, c controlFlags, raw bool) error {
	if host == "" {
		return errors.New("-host is required for control (no discovery)")
	}
	if c.room < 0 || c.room > 1023 {
		return errors.New("-room is required (1-1023)")
	}
	if c.room == 0 && !c.allRooms {
		return errors.New("room 0 is the whole house; pass -allrooms to allow it")
	}
	if c.ch < 0 || c.ch > 255 {
		return fmt.Errorf("channel %d out of range 0-255", c.ch)
	}
	if c.via != "udp" && c.via != "http" {
		return fmt.Errorf("-via must be udp or http")
	}
	// Validate flag combinations before touching the network.
	if c.actionCount() != 1 {
		return errOneAction
	}
	if c.rgbw == "" {
		if _, err := c.action(); err != nil {
			return err
		}
	}

	st := loadBridge(host, raw, true)
	var room *rako.RoomState
	if st != nil {
		room = st.Rooms[c.room]
	}
	steps, err := c.steps(room)
	if err != nil {
		return err
	}
	if !c.force {
		if st == nil {
			return errors.New("could not read bridge config; pass -force to send anyway")
		}
		if room == nil && c.room != 0 {
			return fmt.Errorf("room %d not in bridge config; pass -force to send anyway", c.room)
		}
		for _, s := range steps {
			if room != nil && s.ch != 0 && room.Channel(s.ch) == nil {
				return fmt.Errorf("room %d has no channel %d; pass -force to send anyway", c.room, s.ch)
			}
			if room != nil && s.act.scene > room.NScenes {
				return fmt.Errorf("room %d has scenes 0-%d; pass -force to send anyway", c.room, room.NScenes)
			}
		}
	}

	section("Control")
	if room != nil {
		fmt.Println("before: " + room.Summary())
	}
	type planned struct {
		step
		frame []byte
		url   string
	}
	var plan []planned
	for _, s := range steps {
		p := planned{
			step:  s,
			frame: rako.BuildRequest(c.room, s.ch, s.act.cmd, s.act.data),
			url:   fmt.Sprintf("http://%s/rako.cgi?room=%d&ch=%d&%s", host, c.room, s.ch, s.act.query),
		}
		fmt.Printf("action: room=%d ch=%d %s\n", c.room, s.ch, s.act.desc)
		if c.via == "udp" {
			fmt.Printf("send:   UDP %s:%d %s\n", host, rakoPort, hex.EncodeToString(p.frame))
		} else {
			fmt.Printf("send:   GET %s\n", p.url)
		}
		plan = append(plan, p)
	}
	if c.dryRun {
		fmt.Println("dry run: nothing sent")
		return nil
	}

	// Bind 9761 so the status broadcast echo is seen too. If it is busy
	// (another probe listening), fall back to an ephemeral port: the AOK reply
	// still arrives, the broadcasts do not.
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: rakoPort})
	if err != nil {
		fmt.Println("listen 9761 failed, status echoes will not be seen:", err)
		if conn, err = net.ListenUDP("udp4", &net.UDPAddr{}); err != nil {
			return err
		}
	}
	defer conn.Close()

	bridgeIP := net.ParseIP(host)
	dd := rako.NewDedup(2 * time.Second)
	buf := make([]byte, 2048)

	// read processes incoming packets until the deadline, or until an AOK/
	// AERROR reply when untilReply is set. It returns the reply, if any.
	read := func(deadline time.Time, untilReply bool) string {
		for {
			conn.SetReadDeadline(deadline)
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return ""
			}
			pkt := buf[:n]
			now := time.Now()
			ts := now.Format("15:04:05")
			switch {
			case pkt[0] == 'A' && addr.IP.Equal(bridgeIP):
				reply := strings.TrimSpace(string(pkt))
				fmt.Printf("reply:  %q\n", pkt)
				if untilReply {
					return reply
				}
			case pkt[0] == 'S':
				f, err := rako.ParseStatus(pkt)
				if err != nil {
					fmt.Printf("%s %s: %s %v\n", ts, addr, hex.EncodeToString(pkt), err)
					continue
				}
				if dup, _ := dd.IsDup(now, addr.IP.String(), pkt); dup {
					continue
				}
				fmt.Printf("%s %s: %s\n", ts, addr, f)
				if st != nil {
					if r, ch := st.Apply(f); ch.Any() {
						fmt.Printf("         -> %s\n", r.Summary())
					}
				}
			case pkt[0] == 'D':
				// another client's discovery request
			default:
				fmt.Printf("%s %s: %q\n", ts, addr, pkt)
			}
		}
	}

	failed := 0
	for _, p := range plan {
		ok := false
		switch c.via {
		case "udp":
			if _, err := conn.WriteToUDP(p.frame, &net.UDPAddr{IP: bridgeIP, Port: rakoPort}); err != nil {
				return err
			}
			ok = read(time.Now().Add(2*time.Second), true) == "AOK"
		case "http":
			hc := &http.Client{Timeout: 5 * time.Second}
			resp, err := hc.Get(p.url)
			if err != nil {
				return err
			}
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			ok = resp.StatusCode == 200 && strings.Contains(string(body), "Success!")
			fmt.Printf("reply:  HTTP %s success=%v\n", resp.Status, ok)
		}
		if !ok {
			fmt.Printf("ch %d: no success reply\n", p.ch)
			failed++
		}
	}
	read(time.Now().Add(c.after), false)

	if body := httpGetQuiet(host, "/scenes.htm"); body != nil {
		if sc, err := rako.ParseScenesHTM(string(body)); err == nil {
			if s, ok := sc[c.room]; ok {
				fmt.Printf("scene cache: room %d scene %d\n", c.room, s)
			} else {
				fmt.Printf("scene cache: room %d not cached\n", c.room)
			}
		}
	}
	if room != nil {
		fmt.Println("after:  " + room.Summary())
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d commands got no success reply", failed, len(plan))
	}
	return nil
}

func httpGetQuiet(host, path string) []byte {
	hc := &http.Client{Timeout: 5 * time.Second}
	resp, err := hc.Get("http://" + host + path)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	return b
}
