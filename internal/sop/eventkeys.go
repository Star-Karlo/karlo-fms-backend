package sop

// Event groups.
const (
	groupDriving = "driving"
	groupDashcam = "dashcam"
)

// eventTypes are the ten event types in the order every screen lists them, with
// what applies until a company saves its own.
var eventTypes = []struct {
	key, name, group string
	scored           bool
	weight           float64
	codes            []string // alert codes, as in alert.Taxonomy
}{
	{"overspeed", "Overspeed", groupDriving, true, 1, []string{"SOP_OVERSPEED"}},
	{"harsh", "Harsh Driving", groupDriving, true, 1, []string{"HARSH_BRAKING", "HARSH_ACCEL", "SHARP_TURN"}},
	{"stop", "Stop", groupDriving, true, 1, []string{"SOP_LONG_STOP"}},
	{"idle", "Idle", groupDriving, true, 2, []string{"EXCEEDED_IDLE"}},
	{"overtime", "Overtime Driving", groupDriving, false, 1, []string{"SOP_OVERTIME_DRIVING"}},
	{"drowsy", "Drowsiness / Microsleep", groupDashcam, true, 3, []string{"DMS_EYE_CLOSED", "DMS_FATIGUE", "DMS_YAWN"}},
	{"phone", "Menggunakan Telepon", groupDashcam, true, 2, []string{"DMS_PHONE"}},
	{"distraction", "Distraction", groupDashcam, true, 1, []string{"DMS_DISTRACTION"}},
	{"seatbelt", "Tidak Memakai Sabuk Pengaman", groupDashcam, true, 2, []string{"DMS_SEATBELT"}},
	{"smoking", "Merokok", groupDashcam, true, 1, []string{"DMS_SMOKING"}},
}

// EventName is the name of an event type on every screen, "" for an unknown key.
func EventName(key string) string {
	for _, e := range eventTypes {
		if e.key == key {
			return e.name
		}
	}
	return ""
}

var keyByCode = func() map[string]string {
	m := map[string]string{}
	for _, e := range eventTypes {
		for _, c := range e.codes {
			m[c] = e.key
		}
	}
	return m
}()

// EventKey returns the event type an alert code belongs to, or nil when it
// belongs to none.
func EventKey(code *string) *string {
	if code == nil {
		return nil
	}
	if k, ok := keyByCode[*code]; ok {
		return &k
	}
	return nil
}

// CodeKeys returns every mapped alert code with its event type at the same
// index, the form a query takes.
func CodeKeys() (codes, keys []string) {
	for _, e := range eventTypes {
		for _, c := range e.codes {
			codes, keys = append(codes, c), append(keys, e.key)
		}
	}
	return codes, keys
}
