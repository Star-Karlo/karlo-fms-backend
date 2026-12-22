package sop

// Event groups.
const (
	groupDriving = "driving"
	groupDashcam = "dashcam"
)

// eventTypes are the ten event types in the order every screen lists them, with
// what applies until a company saves its own.
var eventTypes = []struct {
	key, group string
	scored     bool
	weight     float64
	codes      []string // alert codes, as in alert.Taxonomy
}{
	{"overspeed", groupDriving, true, 1, []string{"SOP_OVERSPEED"}},
	{"harsh", groupDriving, true, 1, []string{"HARSH_BRAKING", "HARSH_ACCEL", "SHARP_TURN"}},
	{"stop", groupDriving, true, 1, []string{"SOP_LONG_STOP"}},
	{"idle", groupDriving, true, 2, []string{"EXCEEDED_IDLE"}},
	{"overtime", groupDriving, false, 1, []string{"SOP_OVERTIME_DRIVING"}},
	{"drowsy", groupDashcam, true, 3, []string{"DMS_EYE_CLOSED", "DMS_FATIGUE", "DMS_YAWN"}},
	{"phone", groupDashcam, true, 2, []string{"DMS_PHONE"}},
	{"distraction", groupDashcam, true, 1, []string{"DMS_DISTRACTION"}},
	{"seatbelt", groupDashcam, true, 2, []string{"DMS_SEATBELT"}},
	{"smoking", groupDashcam, true, 1, []string{"DMS_SMOKING"}},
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
