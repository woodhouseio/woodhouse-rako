package rako

import (
	"encoding/hex"
	"encoding/xml"
	"strings"
)

// Config is the parsed /rako.xml of a bridge.
type Config struct {
	Info  BridgeInfo `xml:"info"`
	Rooms []Room     `xml:"rooms>Room"`
}

// BridgeInfo is the <info> block of rako.xml. HostMAC is the stable bridge
// identity.
type BridgeInfo struct {
	Version   string `xml:"version"`
	BuildDate string `xml:"buildDate"`
	HostName  string `xml:"hostName"`
	HostIP    string `xml:"hostIP"`
	HostMAC   string `xml:"hostMAC"`
	DBVersion string `xml:"dbVersion"`
}

// Room is one room of the configuration.
type Room struct {
	ID       int       `xml:"id,attr"`
	Type     string    `xml:"Type"`
	Title    string    `xml:"Title"`
	Mode     string    `xml:"mode"`
	Scenes   []Scene   `xml:"Scene"`
	Channels []Channel `xml:"Channel"`
}

// Scene names a scene of a room.
type Scene struct {
	ID   int    `xml:"id,attr"`
	Name string `xml:"Name"`
}

// Channel is one channel of a room. Levels is the hex string of stored
// levels, one byte per scene (index 0 = scene 1).
type Channel struct {
	ID     int    `xml:"id,attr"`
	Type   string `xml:"type"`
	Name   string `xml:"Name"`
	Levels string `xml:"Levels"`
}

// ParseConfig parses the body of /rako.xml.
func ParseConfig(b []byte) (*Config, error) {
	var c Config
	if err := xml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// StoredLevels decodes Levels, or returns nil when it is not valid hex.
func (c Channel) StoredLevels() []byte {
	b, err := hex.DecodeString(strings.TrimSpace(c.Levels))
	if err != nil {
		return nil
	}
	return b
}
