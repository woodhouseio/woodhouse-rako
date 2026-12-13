// Package fakebridge is a localhost stand-in for a Rako bridge, for tests: a
// UDP server answering 'R' (AOK, AERROR or silence), 'Q' and "DXH", plus an
// HTTP server for /rako.xml and /scenes.htm. It only ever listens on
// 127.0.0.1.
package fakebridge

import (
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/woodhouseio/woodhouse-rako/rako"
)

// DefaultXML is a one-room configuration.
const DefaultXML = `<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC><dbVersion>1</dbVersion></info><rooms><Room id="9"><Title>Living Room</Title><Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55</Levels></Channel></Room></rooms></rako>`

// Bridge is the fake.
type Bridge struct {
	t    testing.TB
	sock *net.UDPConn
	http *httptest.Server

	mu        sync.Mutex
	xml       string
	scenes    string // hex, 2 bytes per room, as in /scenes.htm
	onRequest func(n int, f rako.RequestFrame) string
	discovery []byte
	frames    []rako.RequestFrame
	httpHits  map[string]int
	failHTTP  bool
	failQuery bool
	queries   int
	wg        sync.WaitGroup
	closed    atomic.Bool
}

// New starts a fake bridge serving DefaultXML and an empty scene cache.
func New(t testing.TB) *Bridge {
	t.Helper()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{
		t:         t,
		sock:      sock,
		xml:       DefaultXML,
		discovery: []byte("EXAMPLEBRIDGE\r\n00-00-5E-00-53-01\r\n"),
		httpHits:  map[string]int{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/rako.xml", func(w http.ResponseWriter, r *http.Request) { b.serveHTTP(w, "/rako.xml") })
	mux.HandleFunc("/scenes.htm", func(w http.ResponseWriter, r *http.Request) { b.serveHTTP(w, "/scenes.htm") })
	b.http = httptest.NewServer(mux)
	go b.serve()
	t.Cleanup(b.Close)
	return b
}

func (b *Bridge) serveHTTP(w http.ResponseWriter, path string) {
	b.mu.Lock()
	b.httpHits[path]++
	fail, body := b.failHTTP, b.xml
	if path == "/scenes.htm" {
		body = b.scenes
	}
	b.mu.Unlock()
	if fail {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte(body))
}

// SetXML replaces the served rako.xml.
func (b *Bridge) SetXML(xml string) { b.with(func() { b.xml = xml }) }

// SetScenes replaces the scene cache, as the hex body of /scenes.htm: two
// bytes per room, scene = (b0>>2)&0x0f, room = ((b0&3)<<8)|b1. It also drives
// the UDP 'Q' reply.
func (b *Bridge) SetScenes(hexBody string) { b.with(func() { b.scenes = hexBody }) }

// SetSceneCache sets the cache from a room -> scene map.
func (b *Bridge) SetSceneCache(rooms map[int]int) {
	var sb strings.Builder
	for room, scene := range rooms {
		sb.WriteString(hex.EncodeToString([]byte{byte(scene&0x0f)<<2 | byte(room>>8)&3, byte(room)}))
	}
	b.SetScenes(sb.String())
}

// OnRequest picks the reply to the nth (1-based) 'R' request: "AOK\r\n",
// "AERROR\r\n", or "" for silence. The default is AOK.
func (b *Bridge) OnRequest(f func(n int, fr rako.RequestFrame) string) {
	b.with(func() { b.onRequest = f })
}

// FailHTTP makes /rako.xml and /scenes.htm answer 503.
func (b *Bridge) FailHTTP(fail bool) { b.with(func() { b.failHTTP = fail }) }

// FailQuery makes the bridge ignore UDP 'Q' queries.
func (b *Bridge) FailQuery(fail bool) { b.with(func() { b.failQuery = fail }) }

// HTTPHits counts requests served for a path.
func (b *Bridge) HTTPHits(path string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.httpHits[path]
}

func (b *Bridge) with(f func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f()
}

// Close stops the servers.
func (b *Bridge) Close() {
	if b.closed.Swap(true) {
		return
	}
	b.sock.Close()
	b.http.Close()
	b.wg.Wait()
}

// UDPAddr is the bridge's UDP address.
func (b *Bridge) UDPAddr() *net.UDPAddr { return b.sock.LocalAddr().(*net.UDPAddr) }

// HTTPBase is the base URL of the HTTP server.
func (b *Bridge) HTTPBase() string { return b.http.URL }

// ClientConfig is a rako.ClientConfig that reaches this fake.
func (b *Bridge) ClientConfig() rako.ClientConfig {
	return rako.ClientConfig{
		Host:     "127.0.0.1",
		UDPPort:  b.UDPAddr().Port,
		HTTPBase: b.http.URL,
		Timeout:  200 * time.Millisecond,
	}
}

// Emit sends a datagram (e.g. an 'S' frame) from the bridge socket.
func (b *Bridge) Emit(to *net.UDPAddr, pkt []byte) {
	b.t.Helper()
	if _, err := b.sock.WriteToUDP(pkt, to); err != nil {
		b.t.Fatal(err)
	}
}

// Received returns the 'R' frames received so far.
func (b *Bridge) Received() []rako.RequestFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]rako.RequestFrame(nil), b.frames...)
}

// Reset forgets the received frames.
func (b *Bridge) Reset() { b.with(func() { b.frames = nil }) }

// Queries counts UDP 'Q' queries.
func (b *Bridge) Queries() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.queries
}

// SFrame builds an 'S' status datagram.
func SFrame(room, ch int, cmd byte, data ...byte) []byte {
	body := append([]byte{byte(room>>8) & 3, byte(room), byte(ch), cmd}, data...)
	b := []byte{'S', byte(len(body) + 1)}
	b = append(b, body...)
	return append(b, rako.Checksum(body))
}

func (b *Bridge) serve() {
	buf := make([]byte, 2048)
	for {
		n, src, err := b.sock.ReadFromUDP(buf)
		if err != nil {
			return
		}
		pkt := append([]byte(nil), buf[:n]...)
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			b.handle(pkt, src)
		}()
	}
}

func (b *Bridge) handle(pkt []byte, src *net.UDPAddr) {
	switch pkt[0] {
	case 'R':
		f, err := rako.ParseRequest(pkt)
		if err != nil {
			b.sock.WriteToUDP([]byte("AERROR\r\n"), src)
			return
		}
		b.mu.Lock()
		b.frames = append(b.frames, f)
		n := len(b.frames)
		onRequest := b.onRequest
		b.mu.Unlock()
		reply := "AOK\r\n"
		if onRequest != nil {
			reply = onRequest(n, f)
		}
		if reply != "" {
			b.sock.WriteToUDP([]byte(reply), src)
		}
	case 0x51:
		b.mu.Lock()
		b.queries++
		fail, scenes := b.failQuery, b.scenes
		b.mu.Unlock()
		if fail {
			return
		}
		entries, _ := hex.DecodeString(scenes)
		// 'C' n entries crc, where n counts the entries and the crc. An empty
		// cache is "43 01 ff".
		c := append([]byte{'C', byte(len(entries) + 1)}, entries...)
		c = append(c, rako.Checksum(c[1:]))
		b.sock.WriteToUDP(c, src)
		b.sock.WriteToUDP([]byte{'X', 0xff, rako.Checksum([]byte{0xff})}, src)
	case 'D':
		b.mu.Lock()
		disc := b.discovery
		b.mu.Unlock()
		if string(pkt) == "DXH" && disc != nil {
			b.sock.WriteToUDP(disc, src)
		}
	}
}
