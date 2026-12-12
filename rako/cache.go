package rako

import (
	"encoding/hex"
	"fmt"
	"strings"
)

// sceneEntry decodes one 2-byte scene cache entry.
func sceneEntry(b0, b1 byte) (room, scene int) {
	return int(b0&0x03)<<8 | int(b1), int(b0>>2) & 0x0f
}

// ParseScenesHTM parses the body of /scenes.htm into room -> scene.
func ParseScenesHTM(s string) (map[int]int, error) {
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, err
	}
	if len(b)%2 != 0 {
		return nil, fmt.Errorf("odd length %d", len(b))
	}
	out := map[int]int{}
	for i := 0; i < len(b); i += 2 {
		room, scene := sceneEntry(b[i], b[i+1])
		out[room] = scene
	}
	return out, nil
}

// ChanKey identifies a channel within a bridge.
type ChanKey struct{ Room, Ch int }

// CacheReply accumulates the datagrams answering a UDP 'Q' 0x51 query.
type CacheReply struct {
	Levels     map[ChanKey][]byte // stored level per scene (index 0 = scene 1)
	Scenes     map[int]int        // room -> last scene
	HaveScenes bool
	GotEOF     bool
	Problems   []string
}

// ParseDatagram decodes one reply datagram ('C', 'X' or the 'X' 0xFF EOF).
func (c *CacheReply) ParseDatagram(b []byte) {
	if c.Levels == nil {
		c.Levels = map[ChanKey][]byte{}
		c.Scenes = map[int]int{}
	}
	if len(b) < 2 {
		c.Problems = append(c.Problems, "short datagram "+hex.EncodeToString(b))
		return
	}
	switch b[0] {
	case 'C': // 'C' len entries... crc ; crc covers len + entries
		n := int(b[1])
		if len(b) != 2+n || n < 1 {
			c.Problems = append(c.Problems, "bad C length "+hex.EncodeToString(b))
			return
		}
		if Checksum(b[1:len(b)-1]) != b[len(b)-1] {
			c.Problems = append(c.Problems, "C checksum mismatch "+hex.EncodeToString(b))
		}
		c.HaveScenes = true
		ent := b[2 : len(b)-1]
		if len(ent) == 1 && ent[0] == 0xff { // "no items cached" is 43 01 ff
			return
		}
		for i := 0; i+1 < len(ent); i += 2 {
			room, scene := sceneEntry(ent[i], ent[i+1])
			c.Scenes[room] = scene
		}
	case 'X':
		if Checksum(b[1:len(b)-1]) != b[len(b)-1] {
			c.Problems = append(c.Problems, "X checksum mismatch "+hex.EncodeToString(b[:min(len(b), 8)])+"...")
		}
		if b[1] == 0xff {
			c.GotEOF = true
			return
		}
		body := b[1 : len(b)-1]
		const recLen = 21
		if len(body)%recLen != 0 {
			c.Problems = append(c.Problems, fmt.Sprintf("X body %d bytes, not a multiple of %d", len(body), recLen))
		}
		for i := 0; i+recLen <= len(body); i += recLen {
			r := body[i : i+recLen]
			if r[0] != 0x04 {
				c.Problems = append(c.Problems, fmt.Sprintf("unknown X record type 0x%02x", r[0]))
				continue
			}
			active, deleted := r[1]&0x80 != 0, r[1]&0x40 != 0
			if !active || deleted {
				continue
			}
			room := int(r[1]&0x03)<<8 | int(r[2])
			c.Levels[ChanKey{room, int(r[3])}] = append([]byte(nil), r[4:]...)
		}
	default:
		c.Problems = append(c.Problems, "unknown reply "+hex.EncodeToString(b))
	}
}
