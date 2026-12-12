package rako

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

type rig struct {
	conn   *Conn
	bridge *fakeBridge
	client *Client
	to     *net.UDPAddr // the Conn's address as reachable on loopback
}

func newRig(t *testing.T) *rig {
	t.Helper()
	conn, err := ListenConn(ConnConfig{
		DedupWindow: time.Second,
		// Tell fake senders on 127.0.0.1 apart by port.
		SourceKey: func(a *net.UDPAddr) string { return a.String() },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	b := newFakeBridge(t)
	cl, err := NewClient(conn, ClientConfig{
		Host:     "127.0.0.1",
		UDPPort:  b.addr().Port,
		HTTPBase: b.http.URL,
		Timeout:  150 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{conn: conn, bridge: b, client: cl, to: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: conn.Addr().Port}}
}

func (r *rig) nextStatus(t *testing.T, wait time.Duration) (StatusEvent, bool) {
	t.Helper()
	select {
	case ev := <-r.conn.Status():
		return ev, true
	case <-time.After(wait):
		return StatusEvent{}, false
	}
}

func TestSendAOK(t *testing.T) {
	r := newRig(t)
	if err := r.client.Send(context.Background(), 9, 5, CmdSetLevel, []byte{UseDefaultRate, 0x80}); err != nil {
		t.Fatal(err)
	}
	got := r.bridge.received()
	if len(got) != 1 || got[0].Room != 9 || got[0].Ch != 5 || got[0].Cmd != CmdSetLevel || !slices.Equal(got[0].Data, []byte{1, 0x80}) {
		t.Errorf("frames %+v", got)
	}
}

func TestSendAError(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) { b.onRequest = func(int, RequestFrame) string { return "AERROR\r\n" } })
	err := r.client.Send(context.Background(), 9, 0, CmdIdent, nil)
	if !errors.Is(err, ErrBridge) {
		t.Fatalf("err %v", err)
	}
	if n := len(r.bridge.received()); n != 1 {
		t.Errorf("AERROR was retried: %d frames", n)
	}
}

func TestSendTimeoutRetry(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) {
		b.onRequest = func(n int, _ RequestFrame) string {
			if n == 1 {
				return "" // lost
			}
			return "AOK\r\n"
		}
	})
	if err := r.client.Send(context.Background(), 9, 0, CmdIdent, nil); err != nil {
		t.Fatal(err)
	}
	if n := len(r.bridge.received()); n != 2 {
		t.Errorf("want 1 retry, got %d frames", n)
	}

	r2 := newRig(t)
	r2.bridge.configure(func(b *fakeBridge) { b.onRequest = func(int, RequestFrame) string { return "" } })
	if err := r2.client.Send(context.Background(), 9, 0, CmdIdent, nil); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err %v", err)
	}
	if n := len(r2.bridge.received()); n != 2 {
		t.Errorf("want exactly one retry, got %d frames", n)
	}
}

func TestSendValidates(t *testing.T) {
	r := newRig(t)
	if err := r.client.Send(context.Background(), 1024, 0, CmdIdent, nil); err == nil {
		t.Error("room 1024 accepted")
	}
	if err := r.client.Send(context.Background(), 1, 256, CmdIdent, nil); err == nil {
		t.Error("channel 256 accepted")
	}
	if n := len(r.bridge.received()); n != 0 {
		t.Errorf("invalid sends reached the bridge: %d", n)
	}
}

func TestSendSerialised(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) { b.delay = 30 * time.Millisecond })
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = r.client.Send(context.Background(), 9, i+1, CmdSetLevel, []byte{1, byte(i)})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("send %d: %v", i, err)
		}
	}
	r.bridge.mu.Lock()
	maxIn := r.bridge.maxInflight
	r.bridge.mu.Unlock()
	if maxIn != 1 {
		t.Errorf("max in flight %d, want 1", maxIn)
	}
	if got := len(r.bridge.received()); got != n {
		t.Errorf("%d frames received, want %d", got, n)
	}
}

func TestSendContextCancel(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) { b.onRequest = func(int, RequestFrame) string { return "" } })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := r.client.Send(ctx, 9, 0, CmdIdent, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err %v", err)
	}
}

func TestQueryCacheRouting(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) {
		b.cache = [][]byte{
			mustHex(t, "580480090100007b550000000000000000000000000004800902000000000000000000000000000000000004800903000000000000000000000000000000000004800904000000000000000000000000000000000004800905431900000000000000000000000000000004800d01ffbf7f3f00000000000000000000000000f6"),
			mustHex(t, "4305040d0009e1"),
			mustHex(t, "58ff0008f9"),
		}
	})
	c, err := r.client.QueryCache(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !c.GotEOF || len(c.Levels) != 6 || c.Scenes[13] != 1 || c.Scenes[9] != 0 || len(c.Problems) != 0 {
		t.Errorf("%+v", c)
	}
	select {
	case ev := <-r.conn.Status():
		t.Errorf("cache datagram leaked into status stream: %+v", ev)
	default:
	}
}

func TestQueryCacheTimeout(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) { b.cache = [][]byte{mustHex(t, "4305040d0009e1")} }) // no EOF
	c, err := r.client.QueryCache(context.Background())
	if !errors.Is(err, ErrTimeout) || c == nil || c.Scenes[13] != 1 {
		t.Errorf("err %v reply %+v", err, c)
	}
}

func TestFetchHTTP(t *testing.T) {
	r := newRig(t)
	cfg, err := r.client.FetchConfig(context.Background())
	if err != nil || cfg.Info.HostMAC != "00:00:5E:00:53:01" || len(cfg.Rooms) != 1 {
		t.Errorf("%+v %v", cfg, err)
	}
	sc, err := r.client.FetchScenes(context.Background())
	if err != nil || sc[13] != 1 || sc[9] != 0 {
		t.Errorf("%v %v", sc, err)
	}
}

func TestStatusStream(t *testing.T) {
	r := newRig(t)
	frame := mustHex(t, "5307000d00310001c1")
	r.bridge.emit(r.to, frame)
	ev, ok := r.nextStatus(t, time.Second)
	if !ok {
		t.Fatal("no status event")
	}
	if ev.Frame.Room != 13 || ev.Frame.Cmd != CmdSetScene || !ev.Frame.CRCOK || ev.Src.Port != r.bridge.addr().Port {
		t.Errorf("%+v", ev)
	}
	if string(ev.Raw) != string(frame) {
		t.Errorf("raw %x", ev.Raw)
	}
}

func TestStatusDedup(t *testing.T) {
	r := newRig(t)
	app, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	frame := mustHex(t, "53050009000fe8")
	r.bridge.emit(r.to, frame)
	if _, ok := r.nextStatus(t, time.Second); !ok {
		t.Fatal("bridge frame not delivered")
	}
	app.WriteToUDP(frame, r.to) // app re-broadcast of the same frame
	if ev, ok := r.nextStatus(t, 200*time.Millisecond); ok {
		t.Fatalf("duplicate delivered: %+v", ev)
	}
	// A different frame from the app is not a duplicate.
	app.WriteToUDP(mustHex(t, "530500090000f7"), r.to)
	if ev, ok := r.nextStatus(t, time.Second); !ok || ev.Frame.Cmd != CmdOff {
		t.Fatalf("distinct app frame lost: %+v %v", ev, ok)
	}
}

func TestDiscoveryRequestsIgnored(t *testing.T) {
	r := newRig(t)
	r.bridge.emit(r.to, []byte("D"))
	r.bridge.emit(r.to, []byte("DXH"))
	if ev, ok := r.nextStatus(t, 150*time.Millisecond); ok {
		t.Fatalf("discovery request produced an event: %+v", ev)
	}
	r.bridge.emit(r.to, mustHex(t, "53050009000fe8"))
	if _, ok := r.nextStatus(t, time.Second); !ok {
		t.Fatal("status after discovery requests lost")
	}
}

func TestBadStatusIgnored(t *testing.T) {
	r := newRig(t)
	r.bridge.emit(r.to, mustHex(t, "5399000900"))
	if ev, ok := r.nextStatus(t, 150*time.Millisecond); ok {
		t.Fatalf("malformed frame delivered: %+v", ev)
	}
}

func TestDiscover(t *testing.T) {
	r := newRig(t)
	devs, err := r.conn.Discover(context.Background(), r.bridge.addr(), 300*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 1 || devs[0].Name != "EXAMPLEBRIDGE" || devs[0].MAC != "00:00:5E:00:53:01" ||
		!devs[0].IP.Equal(net.IPv4(127, 0, 0, 1)) || devs[0].Hub {
		t.Errorf("%+v", devs)
	}
	// The socket still works for sends afterwards.
	if err := r.client.Send(context.Background(), 9, 0, CmdIdent, nil); err != nil {
		t.Error(err)
	}
}

func TestDiscoverIgnoresOwnEcho(t *testing.T) {
	r := newRig(t)
	r.bridge.configure(func(b *fakeBridge) { b.discovery = nil })
	// Send the DXH to ourselves: the echo must not show up as a device.
	devs, err := r.conn.Discover(context.Background(), r.to, 150*time.Millisecond)
	if err != nil || len(devs) != 0 {
		t.Errorf("%+v %v", devs, err)
	}
}

func TestParseDiscoveryHub(t *testing.T) {
	d, ok := parseDiscovery([]byte("EXAMPLEHUB\r\n00:00:5E:00:53:02\r\nHUB\r\n2\r\n"), net.IPv4(192, 0, 2, 7))
	if !ok || d.Name != "EXAMPLEHUB" || d.MAC != "00:00:5E:00:53:02" || !d.Hub || d.APIVer != "2" {
		t.Errorf("%+v %v", d, ok)
	}
	if _, ok := parseDiscovery([]byte("junk"), nil); ok {
		t.Error("junk parsed as a device")
	}
}

func TestConnCloseClosesStatus(t *testing.T) {
	conn, err := ListenConn(ConnConfig{})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	select {
	case _, ok := <-conn.Status():
		if ok {
			t.Error("event after close")
		}
	case <-time.After(time.Second):
		t.Error("status channel not closed")
	}
	conn.Close() // idempotent
}
