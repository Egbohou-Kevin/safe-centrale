package health

// --- sensors ---------------------------------------------------------------

// availability records whether a device answers, and for one that does not, the
// times the adapter gives: the latest word says it all. A device that goes offline
// while the alarm guards the house is said at once, one alert per fall: the same word
// repeated (a retained state replayed, a restart, Offline being saved) is no fall.
func (m *Monitor) availability(a Availability) []Action {
	id := a.DeviceID
	if id == m.cfg.HubDeviceID {
		return nil // the hub reports its own faults another way
	}
	if a.Online {
		delete(m.s.Offline, id)
		delete(m.s.Absences, id)
		return nil
	}
	fell := !m.s.Offline[id]
	m.s.Offline[id] = true
	if a.Since.IsZero() && a.Heard.IsZero() {
		delete(m.s.Absences, id)
	} else {
		m.s.Absences[id] = Absence{Since: a.Since, Heard: a.Heard}
	}
	if !fell || !a.Guarded {
		return nil
	}
	// High, above the daily summary: a sensor of a guarded house no longer answers.
	return []Action{Alert{Incident: m.newID(), Kind: AlertDeviceOffline, Urgency: UrgencyHigh, Devices: []string{id}}}
}

func (m *Monitor) battery(b Battery) []Action {
	if b.Percent < 0 || b.Percent > 100 {
		return nil // not a reading
	}
	if b.DeviceID == m.cfg.HubDeviceID {
		if m.cfg.WithoutPower {
			return nil // no module: a reading from one run against the configuration says nothing
		}
		return m.hubBattery(b.Percent)
	}
	switch {
	case b.Percent <= m.cfg.DeviceBatteryLow:
		m.s.LowBattery[b.DeviceID] = true
	case b.Percent > m.cfg.DeviceBatteryRearm:
		delete(m.s.LowBattery, b.DeviceID)
	}
	m.s.Batteries[b.DeviceID] = roundTen(b.Percent)
	return nil
}
