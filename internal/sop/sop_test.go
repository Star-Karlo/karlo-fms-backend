package sop

import (
	"errors"
	"slices"
	"testing"

	"github.com/karlo/fms-backend/internal/store"
)

func find(t *testing.T, events []EventSetting, key string) EventSetting {
	t.Helper()
	for _, e := range events {
		if e.Key == key {
			return e
		}
	}
	t.Fatalf("no event %q", key)
	return EventSetting{}
}

func TestEventDefaults(t *testing.T) {
	seven := int32(17)
	events := eventsFrom([]store.CompanyEventSetting{{EventKey: "phone", Active: false, RecordingS: &seven}})
	var keys []string
	for _, e := range events {
		keys = append(keys, e.Key)
		if (e.RecordingS != nil) != (e.Group == groupDashcam) {
			t.Errorf("%s: recording_s %v for a %s event", e.Key, e.RecordingS, e.Group)
		}
		if e.Scope.Groups == nil || e.Scope.TruckTypes == nil || e.Scope.CargoTypes == nil {
			t.Errorf("%s: a scope list is null", e.Key)
		}
	}
	want := []string{"overspeed", "harsh", "stop", "idle", "overtime", "drowsy", "phone", "distraction", "seatbelt", "smoking"}
	if !slices.Equal(keys, want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
	if e := find(t, events, "overtime"); !e.Active || e.Scored {
		t.Errorf("overtime %+v, want on and not scored", e)
	}
	if e := find(t, events, "drowsy"); !e.Active || !e.Scored || e.Weight != 3 || *e.RecordingS != 10 {
		t.Errorf("drowsy %+v", e)
	}
	if e := find(t, events, "phone"); e.Active || *e.RecordingS != 17 {
		t.Errorf("a saved row must win over the defaults: %+v", e)
	}
}

func TestDecodeAndValidate(t *testing.T) {
	for body, want := range map[string]struct{ code, field string }{
		`{"speed_limit_kmh":0}`:      {"SOP_INVALID_VALUE", "speed_limit_kmh"},
		`{"speed_limit_kmh":200.5}`:  {"SOP_INVALID_VALUE", "speed_limit_kmh"},
		`{"speed_limit_kmh":"fast"}`: {"SOP_INVALID_VALUE", "speed_limit_kmh"},
		`{"speed_limit_kmh":null}`:   {"SOP_INVALID_VALUE", "speed_limit_kmh"},
		`{"overspeed_min":0}`:        {"SOP_INVALID_VALUE", "overspeed_min"},
		`{"stop_max_min":-1}`:        {"SOP_INVALID_VALUE", "stop_max_min"},
		`{"stop_max_min":0}`:         {},
		`{"stop_max_min":45}`:        {},
		`{"idle_min":0}`:             {},
		`{"driving_limit_min":45}`:   {"SOP_INVALID_VALUE", "driving_limit_min"},
		`{"driving_limit_min":0}`:    {"SOP_INVALID_VALUE", "driving_limit_min"},
		`{"rest_reset_min":0}`:       {"SOP_INVALID_VALUE", "rest_reset_min"},
		`{"fuel_theft_min_l":0.5}`:   {"SOP_INVALID_VALUE", "fuel_theft_min_l"},
		`{"door_min_min":-1}`:        {"SOP_INVALID_VALUE", "door_min_min"},
		`{"temp_max_c":-18.5}`:       {},
		`{"temp_max_c":4.2}`:         {"SOP_INVALID_VALUE", "temp_max_c"},
		`{"offline_min":4}`:          {"SOP_INVALID_VALUE", "offline_min"},
		`{"sensor_timeout_min":4}`:   {"SOP_INVALID_VALUE", "sensor_timeout_min"},
		`{"idle_lph":0}`:             {"SOP_INVALID_VALUE", "idle_lph"},
		`{"custom_fuel_price":0}`:    {"SOP_INVALID_VALUE", "custom_fuel_price"},
		`{"custom_fuel_price":null}`: {},
		`{"score_period":"yearly"}`:  {"SOP_INVALID_VALUE", "score_period"},
		`{"score_period":"weekly"}`:  {},
		`{"sensors":{"door":null}}`:  {"SOP_INVALID_VALUE", "sensors.door"},
		`{"sensors":{"doors":true}}`: {"SOP_UNKNOWN_FIELD", ""},
		`{"speedlimit":80}`:          {"SOP_UNKNOWN_FIELD", ""},
		`{`:                          {"INVALID_BODY", ""},
		`[]`:                         {"INVALID_BODY", ""},
		`{"events":{}}`:              {"SOP_INVALID_VALUE", "events"},

		`{"events":[{"key":"speeding"}]}`:                         {"SOP_UNKNOWN_EVENT", "events.speeding"},
		`{"events":[{"key":"phone"},{"key":"phone"}]}`:            {"SOP_UNKNOWN_EVENT", "events.phone"},
		`{"events":[{"key":"phone","weight":-1}]}`:                {"SOP_INVALID_VALUE", "events.phone.weight"},
		`{"events":[{"key":"phone","weight":101}]}`:               {"SOP_INVALID_VALUE", "events.phone.weight"},
		`{"events":[{"key":"phone","weight":2.25}]}`:              {"SOP_INVALID_VALUE", "events.phone.weight"},
		`{"events":[{"key":"phone","weight":2.5}]}`:               {},
		`{"events":[{"key":"phone","recording_s":7}]}`:            {"SOP_INVALID_VALUE", "events.phone.recording_s"},
		`{"events":[{"key":"phone","recording_s":36}]}`:           {"SOP_INVALID_VALUE", "events.phone.recording_s"},
		`{"events":[{"key":"phone","recording_s":10.5}]}`:         {"SOP_INVALID_VALUE", "events.phone.recording_s"},
		`{"events":[{"key":"phone","recording_s":null}]}`:         {"SOP_INVALID_VALUE", "events.phone.recording_s"},
		`{"events":[{"key":"phone","recording_s":8}]}`:            {},
		`{"events":[{"key":"phone","recording_s":35}]}`:           {},
		`{"events":[{"key":"harsh","recording_s":10}]}`:           {"SOP_INVALID_VALUE", "events.harsh.recording_s"},
		`{"events":[{"key":"harsh","recording_s":null}]}`:         {},
		`{"events":[{"key":"phone","group":"dashcam"}]}`:          {},
		`{"events":[{"key":"phone","on":true}]}`:                  {"SOP_UNKNOWN_FIELD", ""},
		`{"events":[{"key":"phone","active":1}]}`:                 {"SOP_INVALID_VALUE", "events.phone.active"},
		`{"events":[{"key":"stop","scope":{"groups":["a",""]}}]}`: {"SOP_INVALID_VALUE", "events.stop.scope.groups"},
		`{"events":[{"key":"stop","scope":{"groups":"a"}}]}`:      {"SOP_INVALID_VALUE", "events.stop.scope.groups"},
	} {
		in, err := decodeUpdate([]byte(body))
		if err == nil {
			err = in.validate()
		}
		var got inputError
		if ie := (*inputError)(nil); errors.As(err, &ie) {
			got = *ie
		} else if err != nil {
			t.Errorf("%s: untyped error %v", body, err)
		}
		if got.code != want.code || got.field != want.field {
			t.Errorf("%s: %q %q, want %q %q", body, got.code, got.field, want.code, want.field)
		}
	}
}

func TestScopeIsReplacedWhole(t *testing.T) {
	e := EventSetting{Weight: 2, Active: true, Scope: Scope{Groups: []string{"g"}, TruckTypes: []string{"t"}, CargoTypes: []string{"c"}}}
	got := EventUpdate{Scope: &Scope{Groups: []string{"g2"}}}.apply(e)
	if !slices.Equal(got.Scope.Groups, []string{"g2"}) || len(got.Scope.TruckTypes) != 0 || len(got.Scope.CargoTypes) != 0 {
		t.Errorf("scope %+v, want only g2", got.Scope)
	}
	if got.Weight != 2 || !got.Active {
		t.Errorf("fields not sent changed: %+v", got)
	}
	if kept := (EventUpdate{}).apply(e); !slices.Equal(kept.Scope.TruckTypes, []string{"t"}) {
		t.Errorf("scope left out must stay: %+v", kept.Scope)
	}
}

func TestApplies(t *testing.T) {
	truck := ScopeVehicle{Group: "g1", TruckType: "t1", CargoTypes: []string{"c1", "c2"}}
	event := func(active bool, s Scope) []EventSetting {
		return []EventSetting{{Key: "stop", Active: active, Scope: s}}
	}
	for name, c := range map[string]struct {
		events []EventSetting
		v      ScopeVehicle
		want   bool
	}{
		"no scope":                       {event(true, Scope{}), truck, true},
		"switched off":                   {event(false, Scope{}), truck, false},
		"one list, matches":              {event(true, Scope{Groups: []string{"g0", "g1"}}), truck, true},
		"one list, other group":          {event(true, Scope{Groups: []string{"g0"}}), truck, false},
		"two lists, both match":          {event(true, Scope{Groups: []string{"g1"}, TruckTypes: []string{"t1"}}), truck, true},
		"two lists, one matches":         {event(true, Scope{Groups: []string{"g1"}, TruckTypes: []string{"t2"}}), truck, false},
		"cargo, any matches":             {event(true, Scope{CargoTypes: []string{"c2", "c9"}}), truck, true},
		"cargo, none matches":            {event(true, Scope{CargoTypes: []string{"c9"}}), truck, false},
		"no master-data link, no scope":  {event(true, Scope{}), ScopeVehicle{}, true},
		"no master-data link, one group": {event(true, Scope{Groups: []string{"g1"}}), ScopeVehicle{}, false},
		"unknown event":                  {nil, truck, false},
	} {
		if got := Applies(c.events, c.v, "stop"); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestIdleRate(t *testing.T) {
	for set, want := range map[float64]float64{3.2: 3.2, 0: 2.5} {
		if got := (Settings{IdleLph: set}).IdleRate(); got != want {
			t.Errorf("idle_lph %v: got %v, want %v", set, got, want)
		}
	}
}
