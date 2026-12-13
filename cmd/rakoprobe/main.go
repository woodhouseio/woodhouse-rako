// Command rakoprobe is a discovery and inspection tool for Rako lighting
// bridges (RA/RTC/WA/WTC-BRIDGE) and hubs (RK-HUB/WK-HUB).
//
// By default it is read-only. Control commands are only sent when one of the
// control flags (-scene, -off, -level, -ident) is given; see control.go.
// Read-only operations performed:
//   - UDP broadcast "DXH" to port 9761 (discovery)
//   - optional UDP "Q" cache query (0x51 0x21) to port 9761
//   - HTTP GET /rako.xml and /scenes.htm (bridge)
//   - TCP 9762 JSON API: SUB, status, query (hub)
//   - passive listen for UDP status broadcasts on 9761 and TCP tracker/feedback
//
// TCP 9761 (telnet/RS232 protocol) is deliberately NOT used: per Rako docs it
// is shared with Rasoft and cannot be used concurrently.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/woodhouseio/woodhouse-rako/rako"
)

const rakoPort = rako.DefaultPort
const hubPort = 9762

func main() {
	host := flag.String("host", "", "skip discovery and probe this host")
	bcast := flag.String("bcast", "255.255.255.255", "broadcast address for discovery")
	wait := flag.Duration("wait", 3*time.Second, "discovery wait time")
	listen := flag.Duration("listen", 0, "after probing, passively listen for UDP status and TCP tracker/feedback for this long")
	udpQuery := flag.Bool("udpquery", true, "send UDP 'Q' scene/level cache query (read-only)")
	raw := flag.Bool("raw", false, "print raw HTTP bodies and UDP replies")
	var ctl controlFlags
	ctl.register()
	flag.Parse()

	if ctl.active() {
		if err := runControl(*host, ctl, *raw); err != nil {
			fmt.Println("control:", err)
			os.Exit(1)
		}
		return
	}

	var hosts []string
	if *host != "" {
		hosts = []string{*host}
	} else {
		hosts = discover(*bcast, *wait)
	}
	if len(hosts) == 0 {
		fmt.Println("no Rako devices discovered")
		os.Exit(1)
	}
	var states []*rako.BridgeState
	for _, h := range hosts {
		if st := loadBridge(h, *raw, *udpQuery); st != nil {
			printState(st)
			states = append(states, st)
		}
		section("TCP JSON API " + h)
		hubJSON(h, *listen)
	}
	if *listen > 0 {
		section("UDP status listen")
		// App echoes carry no bridge identity, so state is only tracked when
		// exactly one bridge is known.
		var st *rako.BridgeState
		if len(states) == 1 {
			st = states[0]
		} else {
			fmt.Printf("%d bridges known; decoding frames without tracking state\n", len(states))
		}
		udpListen(*listen, st)
		if st != nil {
			printState(st)
		}
	}
}

func section(s string) { fmt.Printf("\n===== %s =====\n", s) }

// loadBridge reads config and cached state from a Bridge (read-only).
func loadBridge(h string, raw, udpQuery bool) *rako.BridgeState {
	section("HTTP " + h)
	xmlBody := httpGet(h, "/rako.xml", raw)
	scenesBody := httpGet(h, "/scenes.htm", raw)
	var udp *rako.CacheReply
	if udpQuery {
		section("UDP cache query " + h)
		udp = udpCacheQuery(h, raw)
	}
	cfg, err := rako.ParseConfig(xmlBody)
	if err != nil {
		fmt.Println("rako.xml parse:", err)
		return nil
	}
	scenes, err := rako.ParseScenesHTM(string(scenesBody))
	if err != nil {
		fmt.Println("scenes.htm parse:", err)
	}
	if udp != nil && udp.HaveScenes {
		scenes = udp.Scenes // same data, but CRC-checked
	}
	if udp != nil && len(udp.Problems) > 0 {
		fmt.Println("\nUDP cache problems:")
		for _, p := range udp.Problems {
			fmt.Println("  " + p)
		}
	}
	return rako.NewBridgeState(cfg, scenes, udp)
}

func discover(bcast string, wait time.Duration) []string {
	section("UDP discovery")
	// Send from local port 9761 so the bridge's unicast reply (sent to our
	// source port) hits a predictable port that a firewall can allow. Replies
	// to a broadcast never match conntrack, so they arrive as NEW packets.
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: rakoPort})
	if err != nil {
		fmt.Println("listen 9761 failed, using ephemeral port:", err)
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{})
		if err != nil {
			fmt.Println("listen:", err)
			return nil
		}
	}
	defer conn.Close()
	dst := &net.UDPAddr{IP: net.ParseIP(bcast), Port: rakoPort}
	if _, err := conn.WriteToUDP([]byte("DXH"), dst); err != nil {
		fmt.Println("send:", err)
		return nil
	}
	seen := map[string]bool{}
	var out []string
	deadline := time.Now().Add(wait)
	buf := make([]byte, 2048)
	for {
		conn.SetReadDeadline(deadline)
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		if string(buf[:n]) == "DXH" {
			continue // our own broadcast looped back
		}
		fmt.Printf("reply from %s: %q\n", addr, buf[:n])
		ip := addr.IP.String()
		if !seen[ip] {
			seen[ip] = true
			out = append(out, ip)
		}
	}
	return out
}

func httpGet(host, path string, raw bool) []byte {
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + host + path)
	if err != nil {
		fmt.Printf("GET %s: %v\n", path, err)
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	fmt.Printf("GET %s: %s (%d bytes, %s)\n", path, resp.Status, len(b), resp.Header.Get("Content-Type"))
	if raw {
		fmt.Println(string(b))
	}
	return b
}

func udpCacheQuery(host string, raw bool) *rako.CacheReply {
	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP(host), Port: rakoPort})
	if err != nil {
		fmt.Println("dial:", err)
		return nil
	}
	defer conn.Close()
	// 'Q' + REQ_SCENECACHE|REQ_LEVEL
	if _, err := conn.Write([]byte{0x51, 0x21}); err != nil {
		fmt.Println("send:", err)
		return nil
	}
	c := &rako.CacheReply{}
	buf := make([]byte, 65535)
	for !c.GotEOF {
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, err := conn.Read(buf)
		if err != nil {
			break
		}
		fmt.Printf("reply %d bytes, type %q\n", n, buf[0])
		if raw {
			fmt.Println("  " + hex.EncodeToString(buf[:n]))
		}
		c.ParseDatagram(buf[:n])
	}
	if !c.GotEOF {
		c.Problems = append(c.Problems, "no EOF record received")
	}
	return c
}

func hubJSON(host string, listen time.Duration) {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprint(hubPort)), 5*time.Second)
	if err != nil {
		fmt.Println("dial 9762:", err)
		return
	}
	defer conn.Close()
	r := bufio.NewReaderSize(conn, 1<<20)

	send := func(s string) {
		fmt.Println(">>", s)
		conn.Write([]byte(s + "\r\n"))
	}
	// Read lines until quiet for idle.
	drain := func(idle time.Duration) {
		for {
			conn.SetReadDeadline(time.Now().Add(idle))
			line, err := r.ReadString('\n')
			if line = strings.TrimRight(line, "\r\n"); line != "" {
				fmt.Println("<<", pretty(line))
			}
			if err != nil {
				return
			}
		}
	}

	send(`SUB,JSON,{"version": 2, "client_name": "WOODHOUSE_PROBE", "subscriptions": ["TRACKER", "FEEDBACK"]}`)
	drain(2 * time.Second)
	send(`{"name": "status", "payload": {}}`)
	drain(2 * time.Second)
	for _, q := range []string{"SCENECHANNEL", "LEVEL", "COLOR-LEVEL"} {
		send(fmt.Sprintf(`{"name": "query", "payload": {"queryType": %q, "roomId": 0}}`, q))
		drain(3 * time.Second)
	}
	if listen > 0 {
		fmt.Printf("-- listening for tracker/feedback for %s --\n", listen)
		deadline := time.Now().Add(listen)
		for time.Now().Before(deadline) {
			conn.SetReadDeadline(deadline)
			line, err := r.ReadString('\n')
			if line = strings.TrimRight(line, "\r\n"); line != "" {
				fmt.Printf("%s << %s\n", time.Now().Format("15:04:05"), line)
			}
			if err != nil {
				break
			}
		}
	}
}

func pretty(line string) string {
	var v any
	if json.Unmarshal([]byte(line), &v) != nil {
		return line
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// udpListen prints 'S' status broadcasts, merges duplicates re-broadcast by
// other senders (the Rako app), and applies each frame to st when non-nil.
func udpListen(d time.Duration, st *rako.BridgeState) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{Port: rakoPort})
	if err != nil {
		fmt.Println("listen 9761:", err)
		return
	}
	defer conn.Close()
	conn.SetReadDeadline(time.Now().Add(d))
	dd := rako.NewDedup(2 * time.Second)
	buf := make([]byte, 2048)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		now := time.Now()
		ts := now.Format("15:04:05")
		pkt := buf[:n]
		src := addr.IP.String()
		if pkt[0] == 'D' {
			fmt.Printf("%s %s: discovery request %q (ignored)\n", ts, addr, pkt)
			continue
		}
		f, err := rako.ParseStatus(pkt)
		if err != nil {
			fmt.Printf("%s %s: %s  %v\n", ts, addr, hex.EncodeToString(pkt), err)
			continue
		}
		if dup, from := dd.IsDup(now, src, pkt); dup {
			fmt.Printf("%s %s: %s  (duplicate of %s)\n", ts, addr, hex.EncodeToString(pkt), from)
			continue
		}
		fmt.Printf("%s %s: %s  %s\n", ts, addr, hex.EncodeToString(pkt), f)
		if st == nil {
			continue
		}
		if r, ch := st.Apply(f); ch.Any() {
			fmt.Printf("         -> %s\n", r.Summary())
		}
	}
}
