package sop

import (
	"reflect"
	"testing"
)

func seconds(n int32) *int32 { return &n }

func TestCameraValues(t *testing.T) {
	events := eventsFrom(nil)
	set := func(key string, f func(*EventSetting)) {
		for i := range events {
			if events[i].Key == key {
				f(&events[i])
			}
		}
	}
	set("drowsy", func(e *EventSetting) { e.RecordingS = seconds(20) })
	set("phone", func(e *EventSetting) { e.RecordingS = seconds(35); e.Scope.Groups = []string{"north"} })
	set("smoking", func(e *EventSetting) { e.RecordingS = seconds(8) })
	set("seatbelt", func(e *EventSetting) { e.Active = false; e.RecordingS = seconds(30) })

	want := map[string]int{
		"dms.eyes_closed.pre_record_s": 15, "dms.yawning.pre_record_s": 15,
		"dms.phone.pre_record_s": 30, "dms.smoking.pre_record_s": 3, "dms.distracted.pre_record_s": 5,
	}
	if got := cameraValues(events, ScopeVehicle{Group: "north"}); !reflect.DeepEqual(got, want) {
		t.Errorf("in scope: %v, want %v", got, want)
	}
	want["dms.phone.pre_record_s"] = 5
	if got := cameraValues(events, ScopeVehicle{Group: "south"}); !reflect.DeepEqual(got, want) {
		t.Errorf("out of scope: %v, want %v", got, want)
	}
	for i := range events {
		events[i].Active = false
	}
	if got := cameraValues(events, ScopeVehicle{}); len(got) != 0 {
		t.Errorf("every event off: %v", got)
	}
}

func TestEveryDashcamEventHasCameraAlerts(t *testing.T) {
	for _, e := range eventTypes {
		if (e.group == groupDashcam) != (len(eventAlerts[e.key]) > 0) {
			t.Errorf("%s (%s) has camera alerts %v", e.key, e.group, eventAlerts[e.key])
		}
	}
}

func TestChangesRecording(t *testing.T) {
	base := EventSetting{Key: "phone", Group: groupDashcam, Active: true, Scored: true, Weight: 2, RecordingS: seconds(10), Scope: Scope{}.orEmpty()}
	for name, c := range map[string]struct {
		change func(*EventSetting)
		want   bool
	}{
		"same length":  {func(e *EventSetting) { e.RecordingS = seconds(10) }, false},
		"weight":       {func(e *EventSetting) { e.Weight, e.Scored = 5, false }, false},
		"length":       {func(e *EventSetting) { e.RecordingS = seconds(11) }, true},
		"switched off": {func(e *EventSetting) { e.Active = false }, true},
		"scope":        {func(e *EventSetting) { e.Scope.TruckTypes = []string{"cdd"} }, true},
		"driving":      {func(e *EventSetting) { e.Group, e.Active = groupDriving, false }, false},
	} {
		after := base
		c.change(&after)
		if got := changesRecording(base, after); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestStatusOf(t *testing.T) {
	var cams []camera
	for _, d := range []string{"done", "pending", "sending", "failed", "expired", "none"} {
		cams = append(cams, camera{deviceID: d, plate: "B " + d})
	}
	got := statusOf(cams, map[string]string{"done": "done", "pending": "pending", "sending": "sending", "failed": "failed", "expired": "expired", "removed": "failed"})
	want := RecordingStatus{Cameras: 6, Received: 1, Pending: 2, Failed: 1, Expired: 1,
		NotReceived: []NotReceived{{"B failed", "failed"}, {"B expired", "expired"}, {"B none", "not_sent"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := statusOf(nil, nil); got.NotReceived == nil || got.Cameras != 0 {
		t.Errorf("no cameras: %+v", got)
	}
}
