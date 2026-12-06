package zigbee

import (
	"maps"
	"slices"
	"time"
)

// aliveEvery is how often a device online that speaks is said alive to the hub: often
// enough that the first heartbeat after the hub's start (an Aqara sensor's comes about
// hourly) is never held back for long, rarely enough for a chatty device (a siren).
const aliveEvery = 10 * time.Minute

// heard records that a device spoke, and brings it back online: now is when its
// message reached us, news when Zigbee2MQTT heard it (see spokeAt). A device online
// is said alive (Alive), at most once per aliveEvery, even when its message changes
// nothing: the hub counts it heard (Kevin, 06/12/2026: a door sensor alive, its
// heartbeat at 23:09, was said "not responding" at the arming of 23:31).
func (n *Network) heard(id string, now, news time.Time) []Action {
	n.spokeAt(id, now, news)
	if !n.s.Offline[id] {
		if last, ok := n.alive[id]; ok && now.Before(last.Add(aliveEvery)) {
			return nil
		}
		n.alive[id] = now
		return []Action{Alive{DeviceID: id, Since: now}}
	}
	delete(n.s.Offline, id)
	delete(n.s.Heard, id)
	n.alive[id] = now
	return []Action{Presence{DeviceID: id, Online: true, Since: now}}
}

func (n *Network) left(l Left) []Action {
	d, ok := n.byIEEE(l.IEEE)
	if !ok || n.s.Offline[d.ID] {
		return nil
	}
	n.goneOffline(d.ID)
	return []Action{Presence{DeviceID: d.ID, Since: l.Now, Heard: n.lastHeard(d.ID)}}
}

// markSilent takes offline the devices that have been silent for too long.
func (n *Network) markSilent(now time.Time) []Action {
	var out []Action
	for _, id := range slices.Sorted(maps.Keys(n.s.Devices)) {
		if n.s.Offline[id] || now.Before(n.seen[id].Add(n.offlineAfter(n.s.Devices[id]))) {
			continue
		}
		n.goneOffline(id)
		out = append(out, Presence{DeviceID: id, Since: now, Heard: n.lastHeard(id)})
	}
	return out
}

// goneOffline takes a device offline, and keeps its last news with the state: it no
// longer moves, and it is what tells a message replaying older news after a restart
// (see report).
func (n *Network) goneOffline(id string) {
	n.s.Offline[id] = true
	news, ok := n.news[id]
	if !ok {
		return
	}
	if n.s.Heard == nil {
		n.s.Heard = map[string]time.Time{}
	}
	n.s.Heard[id] = news
}

// spokeAt records that a device spoke. Its silence counts from now, when the message
// reached us; its last news is news, when Zigbee2MQTT heard it. The two differ for a
// message the broker kept while the adapter was down: its arrival is no news of the
// device, and dating the last news from it would tell the owner the door was watched
// longer than it was. The last news never goes back.
func (n *Network) spokeAt(id string, now, news time.Time) {
	n.seen[id] = now
	if last, ok := n.news[id]; !ok || news.After(last) {
		n.news[id] = news
	}
}

// lastHeard is a device's last news, to the minute (the owner needs no more), or zero
// if it did not speak since the adapter started: the start is no news from it.
func (n *Network) lastHeard(id string) time.Time {
	news, ok := n.news[id]
	if !ok {
		return time.Time{}
	}
	return news.Truncate(time.Minute)
}

func (n *Network) offlineAfter(d Device) time.Duration {
	if p, ok := n.byName[d.Profile]; ok && p.OfflineAfter > 0 {
		return p.OfflineAfter
	}
	return n.cfg.OfflineAfter
}
