package rako

import "time"

// Dedup drops copies of a status frame re-broadcast by another sender (the
// Rako phone app echoes every frame while open). Identical payloads from a
// different source within the window are duplicates. Repeats from the same
// source are kept: they are separate events (e.g. repeated STOP releases).
// Not safe for concurrent use.
type Dedup struct {
	Window time.Duration
	seen   []dedupEntry
}

type dedupEntry struct {
	at      time.Time
	src     string
	payload string
}

// NewDedup returns a merger with the given window.
func NewDedup(window time.Duration) *Dedup { return &Dedup{Window: window} }

// IsDup reports whether payload from src duplicates a recent frame from
// another source, and which source that was.
func (d *Dedup) IsDup(now time.Time, src string, payload []byte) (bool, string) {
	keep := d.seen[:0]
	for _, e := range d.seen {
		if now.Sub(e.at) <= d.Window {
			keep = append(keep, e)
		}
	}
	d.seen = keep
	p := string(payload)
	for i, e := range d.seen {
		if e.payload == p && e.src != src {
			// Consume the match so a later genuine repeat is not swallowed.
			d.seen = append(d.seen[:i], d.seen[i+1:]...)
			return true, e.src
		}
	}
	d.seen = append(d.seen, dedupEntry{at: now, src: src, payload: p})
	return false, ""
}
