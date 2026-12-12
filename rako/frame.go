// Package rako implements the Rako Bridge (RA/RTC/WA/WTC-BRIDGE) UDP and HTTP
// protocol and a best-effort room/channel state model. It uses only the
// standard library.
package rako

import (
	"encoding/hex"
	"errors"
	"fmt"
)

// DefaultPort is the UDP port used by bridges and by clients listening for
// status broadcasts.
const DefaultPort = 9761

// Command bytes of 'S' and 'R' frames.
const (
	CmdOff       = 0x00
	CmdFadeUp    = 0x01
	CmdFadeDown  = 0x02
	CmdSC1       = 0x03 // SC1..SC4 = 0x03..0x06, legacy scene commands
	CmdSC4       = 0x06
	CmdIdent     = 0x08
	CmdLevelSet  = 0x0C // legacy level, data = level level
	CmdStore     = 0x0D
	CmdStop      = 0x0F
	CmdCustom232 = 0x2D
	CmdHoliday   = 0x2F
	CmdSetScene  = 0x31 // data = flags scene
	CmdFade      = 0x32 // data = flags level
	CmdSetLevel  = 0x34 // data = flags level
)

// UseDefaultRate is the flags byte for CmdSetScene/CmdSetLevel that selects
// the bridge's default fade rate.
const UseDefaultRate = 0x01

var cmdNames = map[byte]string{
	CmdOff: "OFF", CmdFadeUp: "FADE_UP", CmdFadeDown: "FADE_DOWN",
	0x03: "SC1", 0x04: "SC2", 0x05: "SC3", 0x06: "SC4",
	CmdIdent: "IDENT", CmdLevelSet: "LEVEL_SET", CmdStore: "STORE", CmdStop: "STOP",
	CmdCustom232: "CUSTOM_232", CmdHoliday: "HOLIDAY", CmdSetScene: "SET_SCENE",
	CmdFade: "FADE", CmdSetLevel: "SET_LEVEL",
}

// Checksum returns the frame checksum of b: the two's complement of the sum.
func Checksum(b []byte) byte {
	var s byte
	for _, v := range b {
		s += v
	}
	return -s
}

// StatusFrame is a decoded 'S' broadcast:
// 'S' len roomHi roomLo ch cmd data... crc. The crc covers the bytes after
// len (unlike 'R' frames, where it also covers len).
type StatusFrame struct {
	Room, Ch int
	Cmd      byte
	Data     []byte
	CRCOK    bool
}

// ParseStatus decodes an 'S' datagram. A bad checksum is reported through
// CRCOK, not as an error.
func ParseStatus(b []byte) (StatusFrame, error) {
	if len(b) < 7 || b[0] != 'S' {
		return StatusFrame{}, fmt.Errorf("not a status frame")
	}
	if int(b[1]) != len(b)-2 {
		return StatusFrame{}, fmt.Errorf("length byte %d != %d", b[1], len(b)-2)
	}
	return StatusFrame{
		Room:  int(b[2]&0x03)<<8 | int(b[3]),
		Ch:    int(b[4]),
		Cmd:   b[5],
		Data:  append([]byte(nil), b[6:len(b)-1]...),
		CRCOK: Checksum(b[2:len(b)-1]) == b[len(b)-1],
	}, nil
}

// Scene returns the scene a frame selects, if it is a scene command.
func (f StatusFrame) Scene() (int, bool) {
	switch {
	case f.Cmd == CmdOff:
		return 0, true
	case f.Cmd >= CmdSC1 && f.Cmd <= CmdSC4:
		return int(f.Cmd-CmdSC1) + 1, true
	case f.Cmd == CmdSetScene && len(f.Data) >= 2:
		return int(f.Data[1]), true
	}
	return 0, false
}

// Level returns the level a frame sets, if it is a level command.
func (f StatusFrame) Level() (byte, bool) {
	switch {
	case f.Cmd == CmdLevelSet && len(f.Data) >= 1:
		return f.Data[len(f.Data)-1], true
	case f.Cmd == CmdSetLevel && len(f.Data) >= 2:
		return f.Data[1], true
	}
	return 0, false
}

// IsFade reports whether the frame starts a fade (final level unknown).
func (f StatusFrame) IsFade() bool {
	return f.Cmd == CmdFadeUp || f.Cmd == CmdFadeDown || f.Cmd == CmdFade
}

func (f StatusFrame) String() string {
	name := cmdNames[f.Cmd]
	if name == "" {
		name = fmt.Sprintf("CMD_0x%02x", f.Cmd)
	}
	s := fmt.Sprintf("room=%d ch=%d %s", f.Room, f.Ch, name)
	switch {
	case f.Cmd == CmdSetScene && len(f.Data) >= 2:
		s += fmt.Sprintf(" scene=%d flags=0x%02x", f.Data[1], f.Data[0])
	case f.Cmd >= CmdSC1 && f.Cmd <= CmdSC4:
		s += fmt.Sprintf(" scene=%d", f.Cmd-CmdSC1+1)
	case f.Cmd == CmdSetLevel && len(f.Data) >= 2:
		s += fmt.Sprintf(" level=%s flags=0x%02x", Pct(f.Data[1]), f.Data[0])
	case f.Cmd == CmdLevelSet && len(f.Data) >= 1:
		s += fmt.Sprintf(" level=%s", Pct(f.Data[len(f.Data)-1]))
	case f.Cmd == CmdFade && len(f.Data) >= 2:
		dir := "up"
		if f.Data[0]&1 != 0 {
			dir = "down"
		}
		s += fmt.Sprintf(" %s level=%s", dir, Pct(f.Data[1]))
	default:
		if len(f.Data) > 0 {
			s += " data=" + hex.EncodeToString(f.Data)
		}
	}
	if !f.CRCOK {
		s += " CRC-MISMATCH"
	}
	return s
}

// DecodeStatus renders an 'S' datagram as text, or the parse error.
func DecodeStatus(b []byte) string {
	f, err := ParseStatus(b)
	if err != nil {
		return err.Error()
	}
	return f.String()
}

// Pct formats a 0..255 level as a right-aligned percentage.
func Pct(v byte) string { return fmt.Sprintf("%3d%%", (int(v)*100+127)/255) }

// RequestFrame is an 'R' command frame:
// 'R' len roomHi roomLo ch cmd data... crc. The crc covers len onwards.
type RequestFrame struct {
	Room, Ch int
	Cmd      byte
	Data     []byte
}

// Bytes encodes the frame.
func (r RequestFrame) Bytes() []byte {
	return BuildRequest(r.Room, r.Ch, r.Cmd, r.Data)
}

// BuildRequest builds a UDP 'R' command frame.
func BuildRequest(room, ch int, cmd byte, data []byte) []byte {
	b := []byte{'R', byte(5 + len(data)), byte(room>>8) & 0x03, byte(room), byte(ch), cmd}
	b = append(b, data...)
	return append(b, Checksum(b[1:]))
}

// ParseRequest decodes and verifies an 'R' datagram.
func ParseRequest(b []byte) (RequestFrame, error) {
	if len(b) < 7 || b[0] != 'R' {
		return RequestFrame{}, errors.New("not a request frame")
	}
	if int(b[1]) != len(b)-2 {
		return RequestFrame{}, fmt.Errorf("length byte %d != %d", b[1], len(b)-2)
	}
	if Checksum(b[1:len(b)-1]) != b[len(b)-1] {
		return RequestFrame{}, errors.New("checksum mismatch")
	}
	return RequestFrame{
		Room: int(b[2]&0x03)<<8 | int(b[3]),
		Ch:   int(b[4]),
		Cmd:  b[5],
		Data: append([]byte(nil), b[6:len(b)-1]...),
	}, nil
}
