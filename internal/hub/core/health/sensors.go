package health

// --- sensors ---------------------------------------------------------------

// availability records whether a device answers, and for one that does not, the
// times the adapter gives: the latest word says it all. A device that goes offline is
// said at once, one alert per fall, armed or not (Kevin, 06/12/2026): high while the
// alarm guards the house, low when disarmed. The same word repeated (a retained state
// replayed, a restart, Offline being saved) is no fall.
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
	if !fell {
		return nil
	}
	// High when a sensor of a guarded house no longer answers; low, but said all the
	// same, when the house is disarmed: waiting for the daily summary hid a dead siren.
	urgency := UrgencyLow
	if a.Guarded {
		urgency = UrgencyHigh
	}
	return []Action{Alert{Incident: m.newID(), Kind: AlertDeviceOffline, Urgency: urgency, Devices: []string{id}}}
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

// voltage keeps a sensor's last voltage for the device list; it raises nothing.
func (m *Monitor) voltage(v Voltage) {
	if v.MV < 0 || v.DeviceID == m.cfg.HubDeviceID {
		return // not a reading; the hub's own module is no sensor of the list
	}
	m.s.Voltages[v.DeviceID] = floorTen(v.MV)
}
