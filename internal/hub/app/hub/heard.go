package hub

import (
	"slices"
	"sync"

	"safehome/internal/hub/core/engine"
)

// heardLive is the devices heard live since the hub started. It is not saved: after
// a restart, a device counts as silent until it speaks again (a heartbeat counts: the
// adapter says it online). HandleMessage feeds it,
// the engine's loop reads it.
type heardLive struct {
	mu    sync.Mutex
	heard map[string]bool
}

func (l *heardLive) hear(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.heard == nil {
		l.heard = map[string]bool{}
	}
	l.heard[id] = true
}

// silent lists, sorted, the zone devices not heard since the start, apart from those
// already offline: they are named there once. Nil when there are none.
func (l *heardLive) silent(zones map[string]engine.Zone, offline []string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for id := range zones {
		if !l.heard[id] && !slices.Contains(offline, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
