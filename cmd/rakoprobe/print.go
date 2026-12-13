package main

import (
	"fmt"
	"strings"

	"github.com/woodhouseio/woodhouse-rako/rako"
)

func printState(b *rako.BridgeState) {
	section("Decoded state")
	fmt.Printf("bridge: %s (fw %s, built %s)\n", b.Name, b.Version, b.Build)
	fmt.Printf("stored levels from: %s\n", b.LevelSrc)
	for _, r := range b.SortedRooms() {
		mode := r.Mode
		if mode == "" {
			mode = "default (4+OFF)"
		}
		fmt.Printf("\nRoom %d %q  type=%s  mode=%s\n", r.ID, r.Title, r.Type, mode)
		var sl []string
		for i := 0; i <= r.NScenes; i++ {
			sl = append(sl, fmt.Sprintf("%d=%s", i, r.SceneName(i)))
		}
		fmt.Printf("  scenes: %s\n", strings.Join(sl, ", "))
		if r.Scene >= 0 {
			fmt.Printf("  active scene: %d (%s)\n", r.Scene, r.SceneName(r.Scene))
		} else {
			fmt.Printf("  active scene: %s\n", r.SceneName(r.Scene))
		}
		fmt.Printf("  %-4s %-16s %-8s %-8s  %s\n", "ch", "name", "type", "current", "stored levels S1..S"+fmt.Sprint(r.NScenes))
		for _, c := range r.Channels {
			var st []string
			for i := 0; i < r.NScenes && i < len(c.Stored); i++ {
				st = append(st, rako.Pct(c.Stored[i]))
			}
			fmt.Printf("  %-4d %-16s %-8s %-8s  %s\n", c.ID, c.Name, c.Type, rako.LevelString(c.Level), strings.Join(st, " "))
		}
	}
	if b.StaleStored {
		fmt.Println("\nnote: STORE seen; stored levels may be out of date")
	}
}
