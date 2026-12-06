package zigbeeapp

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"safehome/internal/shared/contract"
	"safehome/internal/shared/driver/drivertest"
	"safehome/internal/shared/inbox"
	"safehome/internal/shared/outbox/outboxtest"
	"safehome/internal/zigbee/core/zigbee"
)

func TestTheStartPublishesTheRegistryAndTheStatus(t *testing.T) {
	r := newRig(t, nil)
	r.settle()
	reg := r.broker.OfType(contract.TypeRegistrySnapshot)
	st := r.broker.OfType(contract.TypeZigbeeStatus)
	if len(reg) != 1 || !reg[0].Retain || reg[0].Topic != contract.RegistryDevicesTopic(site) || len(r.registry().Devices) != 0 {
		t.Fatalf("%+v", reg)
	}
	if !st[0].Retain || st[0].Topic != contract.ZigbeeStatusTopic(site) || r.status().Bridge != contract.BridgeOffline {
		t.Fatalf("%+v", r.status())
	}
	// The "online" the broker kept may date from before a power cut: Zigbee2MQTT is
	// asked whether it runs, and the bridge is online once it answers.
	r.z2m("bridge/state", `{"state":"online"}`, true)
	drivertest.WaitFor(t, "a health check", func() bool { return len(r.rawOn("bridge/request/health_check")) == 1 })
	r.settle()
	if r.status().Bridge != contract.BridgeOffline {
		t.Fatal("not believed before Zigbee2MQTT answers")
	}
	r.retainedOnline()
	drivertest.WaitFor(t, "the bridge online", func() bool { return r.status().Bridge == contract.BridgeOnline })
	r.validateAll()
}

func TestPairingADevice(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.settle()
	if pj := r.rawOn("bridge/request/permit_join"); len(pj) != 1 || pj[0]["time"] != 120.0 {
		t.Fatalf("%+v", pj)
	}
	if rn := r.rawOn("bridge/request/device/rename"); len(rn) != 1 || rn[0]["from"] != "0x01" || rn[0]["to"] != "dev_door" {
		t.Fatalf("%+v", rn)
	}
	added := r.broker.OfType(contract.TypeRegistryDeviceAdded)
	d, _ := contract.DecodeData[contract.RegistryDeviceAddedData](added[0].Env)
	if d.DeviceID != "dev_door" || d.Model != "aqara.contact.mccgq11lm" || !slices.Equal(d.Capabilities, []string{"battery", "contact"}) {
		t.Fatalf("%+v", d)
	}
	if !r.status().Pairing || r.status().Devices != 1 {
		t.Fatalf("%+v", r.status())
	}
	// The address never leaves the adapter.
	for _, m := range r.broker.All() {
		if m.IsEnv && strings.Contains(string(m.Payload), "0x01") {
			t.Fatalf("%s carries the address", m.Env.Type)
		}
	}
	// An unknown model is refused and expelled.
	r.z2m("bridge/event", `{"type":"device_interview","data":{"ieee_address":"0x09","status":"successful","supported":true,"definition":{"model":"WXKG01LM"}}}`, false)
	drivertest.WaitFor(t, "the refusal", func() bool { return len(r.broker.OfType(contract.TypeRegistryDeviceRejected)) == 1 })
	r.settle()
	if rm := r.rawOn("bridge/request/device/remove"); len(rm) != 1 || rm[0]["id"] != "0x09" {
		t.Fatalf("%+v", rm)
	}
	// The window closes after its time.
	r.clock.Advance(2 * time.Minute)
	drivertest.WaitFor(t, "the window closed", func() bool { return !r.status().Pairing })
	r.validateAll()
}

// The trial on real hardware: Zigbee2MQTT refused to open the network and the
// installer's tool went on waiting. The refusal now ends the window and is published.
func TestARefusedOpeningIsPublished(t *testing.T) {
	r := newRig(t, nil)
	ref := r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 300})
	r.answerJoin("")
	drivertest.WaitFor(t, "the window open", func() bool { return r.status().Pairing })
	// A refusal without the transaction awaited (a closing order's) is not about this
	// window.
	r.z2m("bridge/response/permit_join", `{"data":{},"status":"error","error":"Coordinator is busy"}`, false)
	r.settle()
	if !r.status().Pairing || len(r.broker.OfType(contract.TypeRegistryPairFailed)) != 0 {
		t.Fatal("a refusal of another request ended the window")
	}
	// Zigbee2MQTT refuses the next piece.
	r.clock.Advance(244 * time.Second)
	drivertest.WaitFor(t, "the second piece", func() bool { return len(r.rawOn("bridge/request/permit_join")) == 2 })
	if req := r.answerJoin("Coordinator is not started"); req["transaction"] != ref+".2" {
		t.Fatalf("the second piece: %+v", req)
	}
	drivertest.WaitFor(t, "the failure", func() bool { return len(r.broker.OfType(contract.TypeRegistryPairFailed)) == 1 })
	r.settle()
	m := r.broker.OfType(contract.TypeRegistryPairFailed)[0]
	d, _ := contract.DecodeData[contract.RegistryPairFailedData](m.Env)
	if m.Topic != contract.RegistryEventTopic(site) || d.Ref != ref || d.Reason != "Coordinator is not started" {
		t.Fatalf("%s %+v", m.Topic, d)
	}
	if r.status().Pairing {
		t.Fatal("the window is over")
	}
	if !strings.Contains(r.logs.String(), "Zigbee2MQTT refused a request") {
		t.Fatalf("the refusal is logged:\n%s", r.logs.String())
	}
	r.validateAll()
}

// Zigbee2MQTT down or stuck answers nothing: the installer's tool trusted the
// adapter's word that the network was open. The adapter now says so only once
// Zigbee2MQTT confirmed, asks again, then reports the failure.
func TestAnOpeningZigbee2MQTTNeverConfirmsIsAFailure(t *testing.T) {
	r := newRig(t, nil)
	ref := r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 120})
	for n := 1; n <= 3; n++ {
		drivertest.WaitFor(t, "a request", func() bool { return len(r.rawOn("bridge/request/permit_join")) == n })
		r.settle()
		r.clock.Advance(3 * time.Second)
	}
	drivertest.WaitFor(t, "the failure", func() bool { return len(r.broker.OfType(contract.TypeRegistryPairFailed)) == 1 })
	r.settle()
	d, _ := contract.DecodeData[contract.RegistryPairFailedData](r.broker.OfType(contract.TypeRegistryPairFailed)[0].Env)
	if d.Ref != ref || d.Reason != zigbee.ReasonNoJoinAnswer {
		t.Fatalf("%+v", d)
	}
	pj := r.rawOn("bridge/request/permit_join")
	if len(pj) != 4 || pj[0]["transaction"] != ref+".1" || pj[2]["transaction"] != ref+".1" || pj[3]["time"] != 0.0 {
		t.Fatalf("asked 3 times under one transaction, then closed: %+v", pj)
	}
	for _, m := range r.broker.OfType(contract.TypeZigbeeStatus) {
		if st, _ := contract.DecodeData[contract.ZigbeeStatusData](m.Env); st.Pairing {
			t.Fatal("never said open")
		}
	}
	r.validateAll()
}

// A keypad's key sequences carry the access code: Zigbee2MQTT is asked to publish
// its messages at QoS 0 (a device option), so that the broker keeps none for the
// adapter away. Asked at pairing, and again each time Zigbee2MQTT comes online.
func TestAKeypadIsPublishedAtQoS0ByZigbee2MQTT(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.pair("dev_kp", "0x03", "KP-1")
	r.settle()
	want := []map[string]any{{"id": "0x03", "options": map[string]any{"qos": 0.0}}}
	if got := r.rawOn("bridge/request/device/options"); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	r.retainedOnline()
	drivertest.WaitFor(t, "asked again", func() bool { return len(r.rawOn("bridge/request/device/options")) == 2 })
	if got := r.rawOn("bridge/request/device/options")[1]; !reflect.DeepEqual(got, want[0]) {
		t.Fatalf("%+v", got)
	}
}

func TestAStopClosesTheNetworkAndAStartOpensItAgain(t *testing.T) {
	store := drivertest.NewMemStore()
	r := newRig(t, store)
	r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 300})
	r.answerJoin("")
	drivertest.WaitFor(t, "the window open", func() bool { return r.status().Pairing })
	r.settle()
	r.stop()
	pj := r.rawOn("bridge/request/permit_join")
	if len(pj) != 2 || pj[0]["time"] != 254.0 || pj[1]["time"] != 0.0 {
		t.Fatalf("opened for 254 s, then closed at the stop: %+v", pj)
	}

	again := newRig(t, store)
	again.clock.Advance(time.Minute)
	drivertest.WaitFor(t, "the network open again", func() bool { return len(again.rawOn("bridge/request/permit_join")) == 1 })
	if pj := again.rawOn("bridge/request/permit_join"); pj[0]["time"] != 254.0 {
		t.Fatalf("%+v", pj)
	}
}

func TestDeviceMessagesBecomeEventsAndStates(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.z2m("dev_door", `{"contact":true,"battery":90,"linkquality":100}`, false)
	r.settle()
	first := len(sensed(r.broker, "dev_door"))
	if first != 2 {
		t.Fatalf("the first door state and the battery are events: %d", first)
	}
	contact := r.broker.On(contract.DeviceStateTopic(site, "dev_door", "contact"))
	if len(contact) != 1 || !contact[0].Retain {
		t.Fatalf("%+v", contact)
	}
	r.z2m("dev_door", `{"contact":false,"battery":90,"linkquality":100}`, false)
	drivertest.WaitFor(t, "the door event", func() bool { return len(sensed(r.broker, "dev_door")) == first+1 })
	ev := sensed(r.broker, "dev_door")[first]
	d, _ := contract.DecodeData[contract.DeviceEventData](ev.Env)
	if d.Capability != "contact" || d.StringValue() != "open" || ev.Retain {
		t.Fatalf("%+v", d)
	}
	r.validateAll()
}

func TestASirenCommandIsConfirmed(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_siren", "0x02", "HS2WD-E")
	exp := r.clock.Now().Add(30 * time.Second)
	ref := r.order(contract.DeviceCmdTopic(site, "dev_siren"), contract.TypeCommand,
		contract.DeviceCommandData{DeviceID: "dev_siren", Command: contract.CmdSirenOn, Args: contract.DeviceCommandArgs{DurationS: 300}, Exp: contract.TSPtr(exp)})
	drivertest.WaitFor(t, "the request to the siren", func() bool { return len(r.rawOn("0x02/set")) == 1 })
	if w := r.rawOn("0x02/set")[0]["warning"].(map[string]any); w["duration"] != 300.0 || w["mode"] != "burglar" {
		t.Fatalf("%+v", w)
	}
	r.z2m("dev_siren", `{"alarm":"ON"}`, false)
	drivertest.WaitFor(t, "done", func() bool { return len(r.broker.On(contract.DeviceAckTopic(site, "dev_siren"))) == 2 })
	var statuses []string
	for _, m := range r.broker.On(contract.DeviceAckTopic(site, "dev_siren")) {
		a, _ := contract.DecodeData[contract.CommandAckData](m.Env)
		if a.Ref != ref {
			t.Fatalf("%+v", a)
		}
		statuses = append(statuses, a.Status)
	}
	if !slices.Equal(statuses, []string{contract.CmdAccepted, contract.CmdDone}) {
		t.Fatal(statuses)
	}
	// Not confirmed: sent again, then failed.
	r.order(contract.DeviceCmdTopic(site, "dev_siren"), contract.TypeCommand, contract.DeviceCommandData{DeviceID: "dev_siren", Command: contract.CmdSirenOff})
	drivertest.WaitFor(t, "the request", func() bool { return len(r.rawOn("0x02/set")) == 2 })
	for i := range 3 {
		r.clock.WaitTimer(r.t, r.clock.Now().Add(3*time.Second))
		r.clock.Advance(3 * time.Second)
		if i < 2 {
			drivertest.WaitFor(r.t, "sent again", func() bool { return len(r.rawOn("0x02/set")) == 3+i })
		}
	}
	drivertest.WaitFor(t, "failed", func() bool { return len(r.broker.On(contract.DeviceAckTopic(site, "dev_siren"))) == 4 })
	r.validateAll()
}

// The first real hub (25 October 2026): its siren was configured but not paired, and
// each of its orders, retries included, logged the same unknown_device line. The
// failure is still answered each time, but logged once until it changes or a command
// of that device succeeds.
func TestAFailingDeviceCommandIsLoggedOnceUntilItChanges(t *testing.T) {
	r := newRig(t, nil)
	order := func() {
		r.order(contract.DeviceCmdTopic(site, "dev_siren"), contract.TypeCommand,
			contract.DeviceCommandData{DeviceID: "dev_siren", Command: contract.CmdSirenOff})
	}
	acks := func() int { return len(r.broker.On(contract.DeviceAckTopic(site, "dev_siren"))) }
	logged := func() int { return strings.Count(r.logs.String(), "reason=unknown_device") }
	for i := range 3 {
		order()
		drivertest.WaitFor(t, "the failure answered", func() bool { return acks() == i+1 })
	}
	if logged() != 1 {
		t.Fatalf("logged %d times:\n%s", logged(), r.logs.String())
	}
	// Paired now: its command succeeds, and the log says so.
	r.pair("dev_siren", "0x02", "HS2WD-E")
	order()
	r.z2m("dev_siren", `{"alarm":"OFF"}`, false)
	drivertest.WaitFor(t, "succeeded again", func() bool { return strings.Contains(r.logs.String(), "succeeded again") })
	r.validateAll()
}

func TestRemovingADeviceClearsItsStates(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.z2m("dev_door", `{"contact":false,"battery":90}`, false)
	r.settle()
	ref := r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryRemove, contract.RegistryRemoveData{DeviceID: "dev_door"})
	drivertest.WaitFor(t, "removed", func() bool { return len(r.broker.OfType(contract.TypeRegistryDeviceRemoved)) == 1 })
	r.settle()
	d, _ := contract.DecodeData[contract.RegistryDeviceRemovedData](r.broker.OfType(contract.TypeRegistryDeviceRemoved)[0].Env)
	if d.Ref != ref || d.DeviceID != "dev_door" || len(r.registry().Devices) != 0 {
		t.Fatalf("%+v", d)
	}
	if rm := r.rawOn("bridge/request/device/remove"); len(rm) != 1 || rm[0]["id"] != "0x01" {
		t.Fatalf("%+v", rm)
	}
	for _, c := range []string{"availability", "battery", "contact"} {
		msgs := r.broker.On(contract.DeviceStateTopic(site, "dev_door", c))
		last := msgs[len(msgs)-1]
		if !last.Retain || len(last.Payload) != 0 {
			t.Fatalf("%s: the retained state must be cleared: %+v", c, last)
		}
	}
	r.validateAll()
}

func TestAKeypadCodeIsPublishedButNeverLogged(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_kp", "0x03", "KP-1")
	r.z2m("dev_kp", `{"action":"disarm","action_code":"482915"}`, false)
	drivertest.WaitFor(t, "the keypad event", func() bool { return len(sensed(r.broker, "dev_kp")) == 1 })
	d, _ := contract.DecodeData[contract.DeviceEventData](sensed(r.broker, "dev_kp")[0].Env)
	if d.Code != "482915" || d.StringValue() != "disarm" {
		t.Fatalf("%+v", d)
	}
	// A code that is not digits is refused, and still not logged.
	r.z2m("dev_kp", `{"action":"disarm","action_code":"48x915"}`, false)
	r.settle()
	if len(sensed(r.broker, "dev_kp")) != 1 {
		t.Fatal("refused")
	}
	if l := r.logs.String(); strings.Contains(l, "482915") || strings.Contains(l, "48x915") {
		t.Fatalf("a code in the logs:\n%s", l)
	}
	r.validateAll()
}

// A key sequence with the access code goes at QoS 0: the broker keeps none for a hub
// or an agent away (a restart), neither in memory nor in mosquitto.db. One typed then
// is lost, and typed again; the hub would let it expire after a minute anyway. The
// keypad's other events go at QoS 1, like every device event.
func TestAKeypadCodeIsNeverKeptByTheBroker(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_kp", "0x03", "KP-1")
	r.z2m("dev_kp", `{"action":"disarm","action_code":"482915"}`, false)
	r.z2m("dev_kp", `{"action":"arm_all_zones"}`, false)
	drivertest.WaitFor(t, "the keypad events", func() bool { return len(sensed(r.broker, "dev_kp")) == 2 })
	if got := sensed(r.broker, "dev_kp"); got[0].QoS != 0 || got[1].QoS != 1 {
		t.Fatalf("with the code at QoS %d, without at QoS %d", got[0].QoS, got[1].QoS)
	}
}

// Zigbee2MQTT publishes at QoS 1 to the adapter's lasting session: keys pressed while
// the adapter was down arrive when it comes back. Their event keeps the time the key
// was heard (last_seen), so the hub lets an old one expire.
func TestAKeyPressedWhileTheAdapterWasDownKeepsItsTime(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_kp", "0x03", "KP-1")
	heard := r.clock.Now().Add(-2 * time.Hour)
	r.z2m("dev_kp", `{"action":"disarm","action_code":"482915","last_seen":"`+heard.Format(time.RFC3339)+`"}`, false)
	drivertest.WaitFor(t, "the keypad event", func() bool { return len(sensed(r.broker, "dev_kp")) == 1 })
	if ts := sensed(r.broker, "dev_kp")[0].Env.TS.Time; !ts.Equal(heard) {
		t.Fatalf("event written at %v, the key was heard at %v", ts, heard)
	}
	r.validateAll()
}

func TestInvalidMessagesChangeNothing(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_siren", "0x02", "HS2WD-E")
	r.settle()
	before := len(r.broker.All())
	cmd := contract.DeviceCommandData{DeviceID: "dev_siren", Command: contract.CmdSirenOff}
	r.order(contract.DeviceCmdTopic(site, "dev_other"), contract.TypeCommand, cmd)                        // topic and content disagree
	r.order(contract.DeviceCmdTopic(site, "dev_siren"), contract.TypeAlarmAck, cmd)                       // wrong type
	r.order(contract.DeviceCmdTopic(site, "dev_siren"), contract.TypeCommand, map[string]any{"x": 1})     // invalid command
	r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryPair, map[string]any{"duration_s": -5}) // invalid pairing
	r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryRemove, map[string]any{})               // invalid removal
	r.order(contract.RegistryCmdTopic(site), contract.TypeCommand, cmd)                                   // wrong type
	// Not an envelope:
	r.app.HandleMessage(inbox.Message{Topic: contract.DeviceCmdTopic(site, "dev_siren"), Payload: []byte("{")})
	r.app.HandleMessage(inbox.Message{Topic: contract.DeviceCmdTopic("tg-lom-0002", "dev_siren"), Payload: []byte("{}")})
	r.app.HandleMessage(inbox.Message{Topic: "safehome/" + site + "/alarm/cmd", Payload: []byte("{}")})
	r.app.HandleMessage(inbox.Message{Topic: "zigbee2mqtt/dev_siren", Payload: bytes.Repeat([]byte("x"), maxPayload+1)})
	r.z2m("dev_siren", `[1]`, false)
	r.z2m("bridge/response/device/rename", `{"status":"error","error":"no such device"}`, false)
	r.settle()
	if got := len(r.broker.All()); got != before {
		t.Fatalf("%d messages published", got-before)
	}
	if !strings.Contains(r.logs.String(), "no such device") {
		t.Fatal("an error from Zigbee2MQTT is logged")
	}
	// The same order twice is carried out once.
	env, _ := contract.NewEnvelope(site, "test", 1, r.ids.New(), r.clock.Now(), contract.TypeCommand, cmd)
	b, _ := json.Marshal(env)
	r.app.HandleMessage(inbox.Message{Topic: contract.DeviceCmdTopic(site, "dev_siren"), Payload: b})
	r.app.HandleMessage(inbox.Message{Topic: contract.DeviceCmdTopic(site, "dev_siren"), Payload: b})
	r.settle()
	if len(r.rawOn("0x02/set")) != 1 {
		t.Fatal("a duplicate is dropped")
	}
}

func TestTheStatusIsRepeatedAndTheRegistrySurvivesARestart(t *testing.T) {
	const every = 47 * time.Second
	store := drivertest.NewMemStore()
	r := newRig(t, store, func(c *Config) { c.StatusEvery = every })
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.settle()
	before := len(r.broker.OfType(contract.TypeZigbeeStatus))
	r.clock.WaitTimer(t, t0.Add(every))
	r.clock.Advance(every)
	drivertest.WaitFor(t, "the repeated status", func() bool { return len(r.broker.OfType(contract.TypeZigbeeStatus)) == before+1 })
	r.stop()

	again := newRig(t, store)
	again.settle()
	if reg := again.registry(); len(reg.Devices) != 1 || reg.Devices[0].DeviceID != "dev_door" {
		t.Fatalf("%+v", reg)
	}
	again.z2m("dev_door", `{"contact":false}`, true) // retained at start: a state, no event
	again.settle()
	if len(again.broker.On(contract.DeviceEventTopic(site, "dev_door"))) != 0 {
		t.Fatal("no event from a retained message")
	}
}

func TestConfigurationAndDependenciesAreChecked(t *testing.T) {
	good := DefaultConfig(site, zigbee.DefaultConfig(profiles()))
	deps := Deps{Clock: drivertest.NewFakeClock(t0), Store: drivertest.NewMemStore(),
		Publisher: &outboxtest.Broker{}, NewID: contract.NewIDGenerator().New, NewDeviceID: func() string { return "dev_x" }}
	if _, err := New(good, deps); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]func(*Config){
		"site":          func(c *Config) { c.Site = "Lome" },
		"base":          func(c *Config) { c.Base = "" },
		"wildcard":      func(c *Config) { c.Base = "z2m/#" },
		"slash":         func(c *Config) { c.Base = "z2m/" },
		"contract root": func(c *Config) { c.Base = "safehome" },
		"contract site": func(c *Config) { c.Base = "safehome/" + site },
		"outbox":        func(c *Config) { c.Outbox.Size = 0 },
		"status every":  func(c *Config) { c.StatusEvery = 0 },
		"core":          func(c *Config) { c.Zigbee.Attempts = 0 },
	} {
		bad := good
		m(&bad)
		if _, err := New(bad, deps); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	noIDs := deps
	noIDs.NewDeviceID = nil
	if _, err := New(good, noIDs); err == nil {
		t.Error("device ids are required")
	}
	a, _ := New(good, deps)
	want := []string{"zigbee2mqtt/+", "zigbee2mqtt/bridge/state", "zigbee2mqtt/bridge/event", "zigbee2mqtt/bridge/response/#",
		"safehome/" + site + "/device/+/cmd", "safehome/" + site + "/registry/cmd"}
	var got []string
	for _, s := range a.Subscriptions() {
		got = append(got, s.Filter)
		if s.QoS != 1 {
			t.Errorf("%+v", s)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.Run(ctx); err == nil {
		t.Fatal("Run twice")
	}
}

func TestAFailedActionDoesNotHoldBackTheOthers(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_siren", "0x02", "HS2WD-E")
	r.settle()
	err := r.app.loop.Do(context.Background(), func(time.Time) []zigbee.Action {
		return []zigbee.Action{
			zigbee.Ack{Ref: "c1", DeviceID: "dev_siren", Status: "maybe"}, // cannot be built
			zigbee.Send{IEEE: "0x02", Payload: map[string]any{"warning": map[string]any{"mode": "stop"}}},
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	r.settle()
	if len(r.rawOn("0x02/set")) != 1 {
		t.Fatal("the order to the siren must still go out")
	}
	if !strings.Contains(r.logs.String(), "maybe") {
		t.Fatal("the failure is logged")
	}
}

// A message that arrives while the adapter stops (here during its last flush, which
// the broker holds) is given up without an error.
// A message that reaches the adapter once it is stopping is not taken: the broker
// keeps it for the next start (the adapter acknowledges only what it took), and a door
// opened during a restart is not lost.
func TestMessagesDuringShutdownAreGivenUpQuietly(t *testing.T) {
	r := newRig(t, nil)
	r.settle()
	if !r.app.HandleMessage(inbox.Message{Topic: "zigbee2mqtt/bridge/state", Payload: []byte(`{"state":"online"}`)}) {
		t.Fatal("a message is taken while the adapter runs")
	}
	release := r.broker.Hold()
	r.app.repeatStatus(context.Background()) // something left for the last flush
	r.cancel()
	drivertest.WaitFor(t, "the loop to stop", func() bool { return r.app.Alive(context.Background()) != nil })
	r.order(contract.RegistryCmdTopic(site), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 120})
	if r.app.HandleMessage(inbox.Message{Topic: "zigbee2mqtt/dev_door", Payload: []byte(`{"contact":false}`)}) {
		t.Fatal("taken by a stopping adapter")
	}
	release()
	<-r.done
	if strings.Contains(r.logs.String(), "level=ERROR") {
		t.Fatal("an error was logged for a message given up at shutdown")
	}
}

// The broker may deliver an order twice (QoS 1): it is carried out once.
func TestARegistryOrderDeliveredTwiceIsCarriedOutOnce(t *testing.T) {
	r := newRig(t, nil)
	env, _ := contract.NewEnvelope(site, "test", 1, r.ids.New(), r.clock.Now(), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 120})
	b, _ := json.Marshal(env)
	for range 2 {
		r.app.HandleMessage(inbox.Message{Topic: contract.RegistryCmdTopic(site), Payload: b})
	}
	r.settle()
	if pj := r.rawOn("bridge/request/permit_join"); len(pj) != 1 {
		t.Fatalf("%d pairing requests", len(pj))
	}
}

// A pairing order kept by the broker while the adapter was down must not open the
// network hours later, for nobody: the installer's tool gave up long ago.
func TestALateRegistryOrderIsIgnored(t *testing.T) {
	r := newRig(t, nil)
	send := func(written time.Time, typ string, data any) {
		env, _ := contract.NewEnvelope(site, "test", 1, r.ids.New(), written, typ, data)
		b, _ := json.Marshal(env)
		r.app.HandleMessage(inbox.Message{Topic: contract.RegistryCmdTopic(site), Payload: b})
	}
	send(r.clock.Now().Add(-3*time.Hour), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 120})
	r.settle()
	if pj := r.rawOn("bridge/request/permit_join"); len(pj) != 0 || !strings.Contains(r.logs.String(), "level=WARN") {
		t.Fatalf("a late order opened the network: %v", pj)
	}
	send(r.clock.Now().Add(-30*time.Second), contract.TypeRegistryPair, contract.RegistryPairData{DurationS: 120})
	r.settle()
	if pj := r.rawOn("bridge/request/permit_join"); len(pj) != 1 {
		t.Fatalf("a fresh order is carried out: %v", pj)
	}
}

// A device outside the registry that speaks is refused, asked to leave, and said in
// the journal: nobody watches it.
func TestAStrayDeviceIsAskedToLeaveAndJournaled(t *testing.T) {
	r := newRig(t, nil)
	r.z2m("0x00158d00010000aa", `{"contact":true}`, false)
	r.settle()
	if rm := r.rawOn("bridge/request/device/remove"); len(rm) != 1 || rm[0]["id"] != "0x00158d00010000aa" || rm[0]["force"] != nil {
		t.Fatalf("asked to leave: %v", rm)
	}
	if !strings.Contains(r.logs.String(), "level=WARN msg=\"a device outside the registry") {
		t.Fatalf("journaled:\n%s", r.logs.String())
	}
	if len(r.broker.OfType(contract.TypeRegistryDeviceRejected)) != 1 {
		t.Fatal("refused")
	}
	r.z2m("0x00158d00010000aa", `{"contact":true}`, false)
	r.settle()
	if rm := r.rawOn("bridge/request/device/remove"); len(rm) != 2 || rm[1]["force"] != true {
		t.Fatalf("removed by force: %v", rm)
	}
	r.validateAll()
}

// The system clock is set back (an RTC running fast that NTP corrects): Zigbee2MQTT's
// last_seen follows it at once. The core follows the clock as well, or a door opened
// meanwhile would look heard before its last message, and be dropped.
func TestADoorIsHeardAfterTheClockIsSetBack(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	seen := func(at time.Time) string { return `"last_seen":"` + at.Format(time.RFC3339) + `"` }
	r.z2m("dev_door", `{"contact":true,`+seen(r.clock.Now())+`}`, false)
	r.settle()
	before := len(sensed(r.broker, "dev_door"))
	r.clock.Set(r.clock.Now().Add(-30 * time.Minute))
	r.z2m("dev_door", `{"contact":false,`+seen(r.clock.Now().Add(-time.Second))+`}`, false)
	drivertest.WaitFor(t, "the door event", func() bool { return len(sensed(r.broker, "dev_door")) == before+1 })
	ev := sensed(r.broker, "dev_door")[before]
	if d, _ := contract.DecodeData[contract.DeviceEventData](ev.Env); d.StringValue() != "open" {
		t.Fatalf("%+v", d)
	}
}

// A paired device whose profile is gone: its messages are dropped, which the
// adapter says as an error at its start, not only in the debug lines.
func TestADeviceWithoutProfileIsSaidAtTheStart(t *testing.T) {
	store := drivertest.NewMemStore()
	store.Save(keyZigbee, []byte(`{"devices": {"dev_pir": {"id": "dev_pir", "ieee": "0x02", "model": "XYZ", "profile": "site.motion.xyz"}}}`))
	r := newRig(t, store)
	if l := r.logs.String(); !strings.Contains(l, "level=ERROR") || !strings.Contains(l, "device=dev_pir profile=site.motion.xyz") {
		t.Fatalf("logs:\n%s", l)
	}
}

// The Pi has no battery clock: after a power cut it starts from the last time it knew,
// hours late, and NTP sets it forward a few seconds later. A door not heard since the
// start is not silent for those hours: its silence counts the time that really passed
// (26 October 2026, a door "offline" from the start until it was opened). One that stays
// silent for offline_after still goes offline.
func TestAClockSetForwardAtTheStartSilencesNoDevice(t *testing.T) {
	store := drivertest.NewMemStore()
	r := newRig(t, store)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	r.z2m("dev_door", `{"contact":true}`, false)
	r.settle()
	r.stop()

	again := newRig(t, store) // starts from the last time it knew
	again.settle()
	type said struct {
		d  contract.DeviceEventData
		at time.Time
	}
	presence := func() []said {
		var out []said
		for _, m := range again.broker.On(contract.DeviceEventTopic(site, "dev_door")) {
			if d, _ := contract.DecodeData[contract.DeviceEventData](m.Env); d.Capability == contract.CapAvailability {
				out = append(out, said{d, m.Env.TS.Time})
			}
		}
		return out
	}
	start := again.clock.Now()
	again.clock.Set(start.Add(14 * time.Hour)) // NTP
	again.clock.PassTimer(t, time.Minute)      // the status again, through the loop
	again.settle()
	if p := presence(); len(p) != 0 || len(again.status().Offline) != 0 {
		t.Fatalf("the door went offline on a clock set forward: %+v, status %+v", p, again.status())
	}
	again.clock.Advance(4*time.Hour - time.Minute)
	drivertest.WaitFor(t, "the door offline after offline_after", func() bool { return len(presence()) == 1 })
	if p := presence()[0]; p.d.StringValue() != contract.ValOffline || !p.at.Equal(start.Add(18*time.Hour)) {
		t.Fatalf("%+v", p)
	}
	again.validateAll()
}

// sensed is what a device said (its device events), without the adapter's word that it
// is alive (availability).
func sensed(b *outboxtest.Broker, id string) []outboxtest.Message {
	var out []outboxtest.Message
	for _, m := range b.On(contract.DeviceEventTopic(site, id)) {
		if d, err := contract.DecodeData[contract.DeviceEventData](m.Env); err == nil && d.Capability == contract.CapAvailability {
			continue
		}
		out = append(out, m)
	}
	return out
}

// A heartbeat that changes nothing still says the device alive, as an event alone: the
// hub counts it heard since its start (its arming warns of a zone device never heard).
// Kevin, 06/12/2026: a door sensor alive was said "not responding" at the arming.
func TestAHeartbeatSaysTheDeviceAlive(t *testing.T) {
	r := newRig(t, nil)
	r.pair("dev_door", "0x01", "MCCGQ11LM")
	alive := func() int {
		n := 0
		for _, m := range r.broker.On(contract.DeviceEventTopic(site, "dev_door")) {
			if d, _ := contract.DecodeData[contract.DeviceEventData](m.Env); d.Capability == contract.CapAvailability && d.StringValue() == contract.ValOnline {
				n++
			}
		}
		return n
	}
	r.z2m("dev_door", `{"contact":true}`, false)
	r.z2m("dev_door", `{"contact":true}`, false) // the same, at once: said alive once
	r.settle()
	if got := alive(); got != 1 {
		t.Fatalf("said alive %d times, want once", got)
	}
	r.clock.Advance(10 * time.Minute)
	r.z2m("dev_door", `{"contact":true}`, false) // the next heartbeat: nothing changed
	drivertest.WaitFor(t, "alive again", func() bool { return alive() == 2 })
	if len(r.broker.On(contract.DeviceStateTopic(site, "dev_door", contract.CapAvailability))) > 1 {
		t.Fatal("the availability state is published again")
	}
	r.validateAll()
}
