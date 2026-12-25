// Package show prints the results of the examples.
package show

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	sim "example.com/simulation-go"
)

// Attempt prints what happened and what each sandbox enforced.
func Attempt(title string, a sim.Attempt) {
	fmt.Printf("\n%s\n", title)
	fmt.Printf("  ended: %s after %d steps in %s\n", a.End, a.Steps, a.Duration.Round(time.Millisecond))
	for _, name := range slices.Sorted(maps.Keys(a.Players)) {
		p := a.Players[name]
		fmt.Printf("  %s: %d actions, %d rejected, %d missed", name, p.Actions, p.Rejected, p.Missed)
		if p.IdleTicks > 0 || p.Delay > 0 {
			fmt.Printf(", %d idle ticks, reacts in %s", p.IdleTicks, p.Delay.Round(time.Millisecond))
		}
		if p.Left != "" {
			fmt.Printf(", left: %s", p.Left)
		}
		fmt.Println()
	}
	for _, name := range slices.Sorted(maps.Keys(a.Processes)) {
		if text := strings.TrimSpace(a.Processes[name].Stderr); text != "" {
			fmt.Printf("  %s said:\n    %s\n", name, strings.ReplaceAll(text, "\n", "\n    "))
		}
	}
	if a.Grade != nil {
		fmt.Printf("  grade: pass=%t score=%g %s\n", a.Grade.Pass, a.Grade.Score, a.Grade.Notes)
	}
}

// Enforced prints the protections of every sandbox of an attempt.
func Enforced(a sim.Attempt) {
	for _, name := range slices.Sorted(maps.Keys(a.Processes)) {
		p := a.Processes[name]
		fmt.Printf("\nenforced for %s, %s\n", name, p.Image)
		for _, e := range p.Enforced {
			fmt.Printf("  %-18s %s\n", e.Name, e.Detail)
		}
	}
}

// Save writes the log of an attempt.
func Save(path string, a sim.Attempt) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := a.Log.WriteTo(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
