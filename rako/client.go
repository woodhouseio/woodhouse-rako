package rako

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Errors returned by Client.Send.
var (
	// ErrTimeout: no AOK/AERROR after the retry.
	ErrTimeout = errors.New("rako: no reply from bridge")
	// ErrBridge: the bridge answered AERROR (wrapped with the reply text).
	ErrBridge = errors.New("rako: bridge rejected command")
)

// ClientConfig configures a Client.
type ClientConfig struct {
	Host     string        // bridge IP address
	UDPPort  int           // default DefaultPort
	HTTPBase string        // default "http://" + Host
	Timeout  time.Duration // per UDP reply wait, default 2s
	HTTP     *http.Client  // default: 5s timeout
}

// Client talks to one bridge through a shared Conn. Requests are serialised:
// one UDP exchange is in flight per Client. Each bridge IP may have only one
// Client per Conn.
type Client struct {
	conn *Conn
	cfg  ClientConfig
	dst  *net.UDPAddr
	ip   string
	sem  chan struct{}
}

// NewClient returns a client for the bridge at cfg.Host.
func NewClient(conn *Conn, cfg ClientConfig) (*Client, error) {
	ip := net.ParseIP(cfg.Host)
	if ip == nil {
		return nil, fmt.Errorf("rako: bad bridge address %q", cfg.Host)
	}
	if cfg.UDPPort == 0 {
		cfg.UDPPort = DefaultPort
	}
	if cfg.HTTPBase == "" {
		cfg.HTTPBase = "http://" + cfg.Host
	}
	cfg.HTTPBase = strings.TrimRight(cfg.HTTPBase, "/")
	if cfg.Timeout == 0 {
		cfg.Timeout = 2 * time.Second
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 5 * time.Second}
	}
	return &Client{
		conn: conn,
		cfg:  cfg,
		dst:  &net.UDPAddr{IP: ip, Port: cfg.UDPPort},
		ip:   ip.String(),
		sem:  make(chan struct{}, 1),
	}, nil
}

func (c *Client) acquire(ctx context.Context) error {
	select {
	case c.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) release() { <-c.sem }

// Send sends an 'R' frame and waits for AOK. A timeout is retried once; an
// AERROR is returned (wrapping ErrBridge) without retry. The state change is
// reported by the bridge's 'S' broadcast, not by this call.
func (c *Client) Send(ctx context.Context, room, ch int, cmd byte, data []byte) error {
	if room < 0 || room > 1023 {
		return fmt.Errorf("rako: room %d out of range 0-1023", room)
	}
	if ch < 0 || ch > 255 {
		return fmt.Errorf("rako: channel %d out of range 0-255", ch)
	}
	frame := BuildRequest(room, ch, cmd, data)
	if err := c.acquire(ctx); err != nil {
		return err
	}
	defer c.release()
	replies, done := c.conn.awaitReply(c.ip)
	defer done()

	for attempt := 0; attempt < 2; attempt++ {
		for drained := false; !drained; { // stale reply from an earlier attempt
			select {
			case <-replies:
			default:
				drained = true
			}
		}
		if err := c.conn.writeTo(frame, c.dst); err != nil {
			return err
		}
		timer := time.NewTimer(c.cfg.Timeout)
		select {
		case r := <-replies:
			timer.Stop()
			if strings.HasPrefix(r, "AOK") {
				return nil
			}
			return fmt.Errorf("%w: %s", ErrBridge, r)
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return ErrTimeout
}

// QueryCache sends the UDP 'Q' 0x51 0x21 query and collects the 'C'/'X'
// reply datagrams (routed through the Conn) until the EOF record. On a
// timeout the partial reply is returned with an error.
func (c *Client) QueryCache(ctx context.Context) (*CacheReply, error) {
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.release()
	dgrams, done := c.conn.awaitCache(c.ip)
	defer done()

	if err := c.conn.writeTo([]byte{0x51, 0x21}, c.dst); err != nil {
		return nil, err
	}
	r := &CacheReply{Levels: map[ChanKey][]byte{}, Scenes: map[int]int{}}
	for !r.GotEOF {
		timer := time.NewTimer(c.cfg.Timeout)
		select {
		case d := <-dgrams:
			timer.Stop()
			r.ParseDatagram(d)
		case <-timer.C:
			r.Problems = append(r.Problems, "no EOF record received")
			return r, ErrTimeout
		case <-ctx.Done():
			timer.Stop()
			return r, ctx.Err()
		}
	}
	return r, nil
}

func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.HTTPBase+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("rako: GET %s: %s", path, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 256*1024))
}

// FetchConfig reads and parses /rako.xml.
func (c *Client) FetchConfig(ctx context.Context) (*Config, error) {
	b, err := c.get(ctx, "/rako.xml")
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

// FetchScenes reads and parses /scenes.htm (room -> scene).
func (c *Client) FetchScenes(ctx context.Context) (map[int]int, error) {
	b, err := c.get(ctx, "/scenes.htm")
	if err != nil {
		return nil, err
	}
	return ParseScenesHTM(string(b))
}
