package rako

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeBridge is a localhost stand-in for a Rako bridge: a UDP server that
// answers 'R' (AOK, AERROR or silence), 'Q' and "DXH", plus an HTTP server
// for /rako.xml and /scenes.htm.
type fakeBridge struct {
	t    testing.TB
	sock *net.UDPConn
	http *httptest.Server

	// onRequest picks the reply to the nth (1-based) request: "AOK\r\n",
	// "AERROR\r\n", or "" for silence. Default AOK.
	onRequest func(n int, f RequestFrame) string
	delay     time.Duration // before replying

	cache     [][]byte // datagrams sent in answer to Q
	discovery []byte   // reply to DXH

	mu          sync.Mutex
	frames      []RequestFrame
	queries     int
	inflight    int
	maxInflight int
	wg          sync.WaitGroup
	closed      atomic.Bool
}

const (
	fakeXML    = `<rako><info><hostName>EXAMPLEBRIDGE</hostName><hostMAC>00:00:5E:00:53:01</hostMAC></info><rooms><Room id="9"><Title>Living Room</Title><Channel id="1"><type>Default</type><Name>Lamp</Name><Levels>00007B55</Levels></Channel></Room></rooms></rako>`
	fakeScenes = "040D0009"
)

func newFakeBridge(t testing.TB) *fakeBridge {
	t.Helper()
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeBridge{t: t, sock: sock, discovery: []byte("EXAMPLEBRIDGE\r\n00:00:5E:00:53:01\r\n")}
	mux := http.NewServeMux()
	mux.HandleFunc("/rako.xml", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(fakeXML)) })
	mux.HandleFunc("/scenes.htm", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(fakeScenes)) })
	b.http = httptest.NewServer(mux)
	go b.serve()
	t.Cleanup(b.close)
	return b
}

// configure changes the behaviour fields safely while the server runs.
func (b *fakeBridge) configure(f func(b *fakeBridge)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}

func (b *fakeBridge) close() {
	if b.closed.Swap(true) {
		return
	}
	b.sock.Close()
	b.http.Close()
	b.wg.Wait()
}

func (b *fakeBridge) addr() *net.UDPAddr { return b.sock.LocalAddr().(*net.UDPAddr) }

// emit sends a datagram (e.g. an 'S' frame) from the bridge socket.
func (b *fakeBridge) emit(to *net.UDPAddr, pkt []byte) {
	b.t.Helper()
	if _, err := b.sock.WriteToUDP(pkt, to); err != nil {
		b.t.Fatal(err)
	}
}

func (b *fakeBridge) received() []RequestFrame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]RequestFrame(nil), b.frames...)
}

func (b *fakeBridge) serve() {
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

func (b *fakeBridge) handle(pkt []byte, src *net.UDPAddr) {
	switch pkt[0] {
	case 'R':
		f, err := ParseRequest(pkt)
		if err != nil {
			b.sock.WriteToUDP([]byte("AERROR\r\n"), src)
			return
		}
		b.mu.Lock()
		b.frames = append(b.frames, f)
		n := len(b.frames)
		b.inflight++
		b.maxInflight = max(b.maxInflight, b.inflight)
		delay, onRequest := b.delay, b.onRequest
		b.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		reply := "AOK\r\n"
		if onRequest != nil {
			reply = onRequest(n, f)
		}
		b.mu.Lock()
		b.inflight--
		b.mu.Unlock()
		if reply != "" {
			b.sock.WriteToUDP([]byte(reply), src)
		}
	case 0x51:
		b.mu.Lock()
		b.queries++
		cache := b.cache
		b.mu.Unlock()
		for _, d := range cache {
			b.sock.WriteToUDP(d, src)
		}
	case 'D':
		b.mu.Lock()
		disc := b.discovery
		b.mu.Unlock()
		if string(pkt) == "DXH" && disc != nil {
			b.sock.WriteToUDP(disc, src)
		}
	}
}
