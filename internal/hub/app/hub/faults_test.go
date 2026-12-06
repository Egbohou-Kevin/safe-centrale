package hub

import (
	"slices"
	"testing"
	"time"

	"safehome/internal/hub/core/engine"
	"safehome/internal/shared/contract"
	"safehome/internal/shared/driver/drivertest"
)

func TestArmingWarnsOfSilentDevicesAndWeakBatteries(t *testing.T) {
	r := newRig(t, nil)
	r.start()
	r.offline(devBack, time.Time{})
	r.device(devMotion, contract.CapBattery, "9")
	r.settle()

	ref := r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	r.mustBe(engine.ModeArming) // never refused for a fault
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	r.settle()

	arming := dataOf[contract.ArmingData](t, eventsOf(r, contract.TypeAlarmArming)[0])
	if !slices.Equal(arming.Offline, []string{devBack}) || !slices.Equal(arming.LowBattery, []string{devMotion}) {
		t.Fatalf("arming event %+v", arming)
	}
	ack := dataOf[contract.AlarmAckData](t, eventsOf(r, contract.TypeAlarmAck)[0])
	if ack.Ref != ref || ack.Status != contract.AckDone ||
		!sameList(ack.Detail["offline"], devBack) || !sameList(ack.Detail["low_battery"], devMotion) {
		t.Fatalf("reply %+v", ack)
	}
	r.validateAll()
}

func TestArmingWithoutFaultsSaysNothingMore(t *testing.T) {
	r := newRig(t, nil)
	r.start()
	r.offline(devBack, time.Time{})
	r.online(devBack) // back
	r.hearAll()
	r.settle()
	r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	r.settle()
	arming := dataOf[contract.ArmingData](t, eventsOf(r, contract.TypeAlarmArming)[0])
	ack := dataOf[contract.AlarmAckData](t, eventsOf(r, contract.TypeAlarmAck)[0])
	if arming.Offline != nil || arming.LowBattery != nil || arming.Silent != nil || ack.Detail != nil {
		t.Fatalf("%+v %+v", arming, ack)
	}
}

func TestARefusedArmingCarriesOnlyItsReason(t *testing.T) {
	r := newRig(t, nil)
	r.start()
	r.device(devMotion, contract.CapBattery, "9")
	r.device(devDoor, contract.CapContact, "open")
	r.settle()
	r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	ack := dataOf[contract.AlarmAckData](t, eventsOf(r, contract.TypeAlarmAck)[0])
	if ack.Status != contract.AckRefused || ack.Detail["low_battery"] != nil {
		t.Fatalf("%+v", ack)
	}
}

func TestArmingNamesTheSensorsNotHeardSinceTheStart(t *testing.T) {
	r := newRig(t, nil)
	r.start()
	r.device(devDoor, contract.CapContact, "closed") // heard live
	r.offline(devBack, time.Time{})                  // named once, as offline
	r.settle()

	ref := r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	r.mustBe(engine.ModeArming) // never refused for a silent sensor
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	r.settle()

	arming := dataOf[contract.ArmingData](t, eventsOf(r, contract.TypeAlarmArming)[0])
	if !slices.Equal(arming.Silent, []string{devMotion}) || !slices.Equal(arming.Offline, []string{devBack}) {
		t.Fatalf("arming event %+v", arming)
	}
	ack := dataOf[contract.AlarmAckData](t, eventsOf(r, contract.TypeAlarmAck)[0])
	if ack.Ref != ref || ack.Status != contract.AckDone || !sameList(ack.Detail["silent"], devMotion) {
		t.Fatalf("reply %+v", ack)
	}
	r.validateAll()
}

// A sensor heard once, by any live word, leaves the list; the adapter saying it is
// online is not the sensor's word.
func TestASensorHeardOnceIsNoLongerSilent(t *testing.T) {
	r := newRig(t, nil)
	r.start()
	r.device(devDoor, contract.CapContact, "closed")
	r.device(devBack, contract.CapAvailability, contract.ValOnline)    // a heartbeat: it spoke
	r.device(devMotion, contract.CapAvailability, contract.ValOffline) // the adapter's word only
	r.settle()
	r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	r.settle()
	if arming := dataOf[contract.ArmingData](t, eventsOf(r, contract.TypeAlarmArming)[0]); !slices.Equal(arming.Silent, []string{devMotion}) {
		t.Fatalf("%+v", arming)
	}

}

func TestARetainedStateReplayedAtStartIsNotASignOfLife(t *testing.T) {
	r := newRig(t, nil, func(c *Config) { c.BootWindow = 50 * time.Millisecond })
	for _, id := range []string{devDoor, devBack} {
		r.send(contract.DeviceStateTopic(site, id, contract.CapContact), contract.TypeDeviceState, event(id, contract.CapContact, "closed"))
	}
	r.send(contract.DeviceStateTopic(site, devMotion, contract.CapBattery), contract.TypeDeviceState, event(devMotion, contract.CapBattery, "90"))
	r.start()
	r.settle()
	r.order(contract.CmdArm, contract.CommandArgs{}, contract.OriginApp, "u_owner")
	r.mustBe(engine.ModeArming)
	drivertest.WaitFor(t, "the reply", func() bool { return len(eventsOf(r, contract.TypeAlarmAck)) == 1 })
	r.settle()
	arming := dataOf[contract.ArmingData](t, eventsOf(r, contract.TypeAlarmArming)[0])
	if !slices.Equal(arming.Silent, []string{devBack, devDoor, devMotion}) {
		t.Fatalf("%+v", arming)
	}
}

// hearAll gives each zone device of the test shop a live word, so none is silent.
func (r *rig) hearAll() {
	r.t.Helper()
	for _, id := range []string{devDoor, devBack, devMotion} {
		r.device(id, contract.CapLink, "100")
	}
}

// sameList tells whether a decoded JSON value is the list of the one device.
func sameList(v any, dev string) bool {
	l, ok := v.([]any)
	return ok && len(l) == 1 && l[0] == dev
}
