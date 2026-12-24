package sop

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

const (
	// A clip runs about this long after the alert, one camera-wide setting we
	// do not change. The rest of recording_s is kept from before the alert.
	secondsAfterAlert = 5
	// What every camera keeps from before the alert until a company changes it.
	standardBeforeAlert = defaultRecordingS - secondsAfterAlert
	// The longest the telemetry service waits for an offline camera.
	recordingWait = 7 * 24 * time.Hour
)

// eventAlerts are the camera alerts of each dashcam event, as the telemetry
// service names them. Severe eye closure, fatigue and severe yawning also belong
// to drowsy, but telemetry keeps them read-only until they are tried on a camera,
// and one read-only setting refuses the whole job.
var eventAlerts = map[string][]string{
	"drowsy":      {"dms.eyes_closed", "dms.yawning"},
	"phone":       {"dms.phone"},
	"smoking":     {"dms.smoking"},
	"distraction": {"dms.distracted"},
	"seatbelt":    {"dms.seatbelt"},
}

// cameraValues leaves a switched-off event out, so the camera keeps its last
// length for it. An event whose scope leaves the truck out gets the standard one.
func cameraValues(events []EventSetting, v ScopeVehicle) map[string]int {
	out := map[string]int{}
	for _, e := range events {
		if e.Group != groupDashcam || !e.Active || e.RecordingS == nil {
			continue
		}
		before := standardBeforeAlert
		if Applies(events, v, e.Key) {
			before = int(*e.RecordingS) - secondsAfterAlert
		}
		for _, a := range eventAlerts[e.Key] {
			out[a+".pre_record_s"] = before
		}
	}
	return out
}

func changesRecording(before, after EventSetting) bool {
	return after.Group == groupDashcam && (before.Active != after.Active ||
		!reflect.DeepEqual(before.RecordingS, after.RecordingS) || !reflect.DeepEqual(before.Scope, after.Scope))
}

type Recorder struct {
	pool *db.Pool
	tel  *telemetry.Client
}

func NewRecorder(pool *db.Pool, tel *telemetry.Client) Recorder { return Recorder{pool, tel} }

const (
	stateDone    = "done"
	stateFailed  = "failed"
	stateExpired = "expired"
	stateNotSent = "not_sent"
)

type camera struct {
	deviceID, plate string
	values          map[string]int
}

// cameras is empty while every dashcam event is off: there is nothing to send.
func cameras(ctx context.Context, tx pgx.Tx, tenantID int64) ([]camera, error) {
	rows, err := store.New(tx).ListOwnCameras(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		ids[i] = r.VehicleID
	}
	events, vehicles, err := LoadScope(ctx, tx, tenantID, ids)
	if err != nil {
		return nil, err
	}
	var out []camera
	for _, r := range rows {
		if v := cameraValues(events, vehicles[r.VehicleID]); len(v) > 0 {
			out = append(out, camera{r.VssDeviceID, r.LicensePlate, v})
		}
	}
	return out, nil
}

// states takes jobIDs oldest first and returns each camera's state in the newest
// job that holds it, and that job's id. A camera in no job is missing.
func (r Recorder) states(ctx context.Context, jobIDs []string) (state, newest map[string]string, err error) {
	state, newest = map[string]string{}, map[string]string{}
	for _, id := range jobIDs {
		job, err := r.tel.DashcamControlJob(ctx, id)
		var se *telemetry.StatusError
		if errors.As(err, &se) && se.Code == http.StatusNotFound {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		for _, t := range job.Targets {
			state[t.DeviceID], newest[t.DeviceID] = t.Status, id
		}
	}
	return state, newest, nil
}

func needsResend(state string) bool {
	return state == "" || state == stateFailed || state == stateExpired
}

// Resend queues the current values for the cameras that failed, expired or were
// never sent to. Cameras still waiting for a job are left alone.
func (r Recorder) Resend(ctx context.Context, tenantID int64, actor string) error {
	return r.send(ctx, tenantID, func(cams []camera, jobIDs []string) ([]camera, []string, error) {
		if len(cams) == 0 {
			return nil, jobIDs, nil
		}
		state, newest, err := r.states(ctx, jobIDs)
		if err != nil {
			return nil, nil, err
		}
		var todo []camera
		current := map[string]bool{}
		for _, c := range cams {
			if needsResend(state[c.deviceID]) {
				todo = append(todo, c)
			} else {
				current[newest[c.deviceID]] = true
			}
		}
		// A camera that always fails would add a job on every save.
		return todo, slices.DeleteFunc(jobIDs, func(id string) bool { return !current[id] }), nil
	}, actor)
}

// SendTo queues the current values for one camera, whatever it has received.
func (r Recorder) SendTo(ctx context.Context, tenantID int64, deviceID, actor string) error {
	return r.send(ctx, tenantID, func(cams []camera, jobIDs []string) ([]camera, []string, error) {
		return slices.DeleteFunc(cams, func(c camera) bool { return c.deviceID != deviceID }), jobIDs, nil
	}, actor)
}

// send keeps the settings row locked while it queues, so of two saves the cameras get the
// later one last. It goes on when the caller hangs up: a job whose id is not
// stored would show its cameras as never sent to.
func (r Recorder) send(ctx context.Context, tenantID int64, pick func([]camera, []string) ([]camera, []string, error), actor string) error {
	ctx = context.WithoutCancel(ctx)
	var queueErr error
	err := db.Tx(ctx, r.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		row, err := q.GetSopSettings(ctx, tenantID)
		if err != nil {
			return err
		}
		cams, err := cameras(ctx, tx, tenantID)
		if err != nil {
			return err
		}
		todo, keep, err := pick(cams, row.RecordingJobIds)
		if err != nil || len(todo) == 0 {
			return err
		}
		ids, err := r.queue(ctx, todo, actor)
		if len(ids) == 0 {
			return err
		}
		queueErr = err // the jobs made before the failure are still stored
		return q.SetRecordingJobs(ctx, store.SetRecordingJobsParams{TenantID: tenantID, JobIds: append(keep, ids...)})
	})
	return errors.Join(err, queueErr)
}

// queue also returns the jobs made before an error.
func (r Recorder) queue(ctx context.Context, cams []camera, actor string) (jobIDs []string, err error) {
	groups := map[string][]string{}
	values := map[string]map[string]int{}
	var order []string
	for _, c := range cams {
		b, err := json.Marshal(c.values) // sorts the keys
		if err != nil {
			return nil, err
		}
		k := string(b)
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k], values[k] = append(groups[k], c.deviceID), c.values
	}
	for _, k := range order {
		for devices := range slices.Chunk(groups[k], telemetry.MaxControlDevices) {
			id, err := r.tel.DashcamQueueSettingValues(ctx, devices, values[k], actor, recordingWait)
			if err != nil {
				return jobIDs, err
			}
			jobIDs = append(jobIDs, id)
		}
	}
	return jobIDs, nil
}

// RecordingStatus says which of the company's dashcams have the latest recording
// lengths. All zero while every dashcam event is off.
type RecordingStatus struct {
	// Cameras are the company's dashcams on a truck, without copies of another
	// company's camera.
	Cameras  int `json:"cameras"`
	Received int `json:"received"`
	// Pending cameras get the values when they come online, within 7 days.
	Pending int `json:"pending"`
	Failed  int `json:"failed"`
	Expired int `json:"expired"`
	// NotReceived are the cameras the next save sends to again, by plate.
	NotReceived []NotReceived `json:"not_received"`
}

type NotReceived struct {
	LicensePlate string `json:"license_plate"`
	Status       string `json:"status" enums:"failed,expired,not_sent"`
}

func statusOf(cams []camera, state map[string]string) RecordingStatus {
	out := RecordingStatus{Cameras: len(cams), NotReceived: []NotReceived{}}
	for _, c := range cams {
		s := state[c.deviceID]
		switch s {
		case stateDone:
			out.Received++
		case stateFailed:
			out.Failed++
		case stateExpired:
			out.Expired++
		case "":
			s = stateNotSent
		default:
			out.Pending++
		}
		if needsResend(state[c.deviceID]) {
			out.NotReceived = append(out.NotReceived, NotReceived{c.plate, s})
		}
	}
	return out
}

// recordingStatus godoc
//
//	@Summary		Which dashcams received the latest recording lengths
//	@Description	Counts each of the company's dashcams on a truck once, by its newest delivery. `not_received` lists the cameras the next save of the SOP's `events` sends to again; cameras still waiting are not in it. Every count is 0 while all dashcam events are off.
//	@Tags			company
//	@Security		BearerAuth
//	@Produce		json
//	@Success		200	{object}	sop.RecordingStatus
//	@Failure		500	{object}	map[string]string
//	@Failure		502	{object}	map[string]string
//	@Router			/v1/company/sop/recording-status [get]
func (h *Handler) recordingStatus(w http.ResponseWriter, r *http.Request) {
	tenantID := auth.EffectiveTenant(r)
	var cams []camera
	var jobIDs []string
	err := db.Tx(r.Context(), h.pool, tenantID, func(tx pgx.Tx) error {
		row, err := findRow(r.Context(), store.New(tx), tenantID)
		if err != nil {
			return err
		}
		jobIDs = row.RecordingJobIds
		cams, err = cameras(r.Context(), tx, tenantID)
		return err
	})
	if err != nil {
		log.Printf("sop: recording status (tenant %d): %v", tenantID, err)
		httpx.ErrorCode(w, http.StatusInternalServerError, "INTERNAL_ERROR", "", "could not load the cameras")
		return
	}
	var state map[string]string
	if len(cams) > 0 {
		if state, _, err = h.recorder.states(r.Context(), jobIDs); err != nil {
			log.Printf("sop: recording status (tenant %d): %v", tenantID, err)
			httpx.ErrorCode(w, http.StatusBadGateway, "TELEMETRY_UNAVAILABLE", "", "camera platform unreachable")
			return
		}
	}
	httpx.JSON(w, http.StatusOK, statusOf(cams, state))
}
