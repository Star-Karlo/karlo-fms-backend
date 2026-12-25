package dashcam

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/store"
)

// The sound a camera plays, as the camera vendor gave it for now: raw PCM, 16-bit
// signed, mono, no header. Little-endian is our assumption. The TMS recorder
// converts to the same format, so a change here changes it there too.
const (
	pcmSampleRate   = 8000
	pcmSampleBytes  = 2
	maxVoiceSeconds = 60
	maxVoiceBytes   = maxVoiceSeconds * pcmSampleRate * pcmSampleBytes
)

// Voice slots a message may take, of the camera's 35. One until the vendor
// confirms that a new file leaves the other slots alone; then 1 to 35.
const (
	voiceSlotMin = 35
	voiceSlotMax = 35
)

// voiceWait is how long a message waits for an offline camera. Short, because
// a driver should not hear hours later what was meant for now.
const voiceWait = 60 * time.Minute

// VoiceJob is the delivery of a recorded message to the camera, not its playing.
type VoiceJob struct {
	JobID  string `json:"job_id"`
	Status string `json:"status" enums:"pending,sending,delivering,done,failed,expired"`
}

var errNoVoiceSlot = errors.New("no free voice slot")

func slotsAfter(last, lo, hi int16) []int16 {
	n := hi - lo + 1
	start := last + 1 - lo
	if start < 0 || start >= n {
		start = 0
	}
	out := make([]int16, n)
	for i := range n {
		out[i] = lo + (start+i)%n
	}
	return out
}

func slotName(slot int16) string { return fmt.Sprintf("%03d", slot) }

// voiceTar packs the sound for a slot. The camera takes the slot from the file
// name: our best guess, the vendor has not confirmed it.
func voiceTar(slot int16, pcm []byte) ([]byte, error) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.WriteHeader(&tar.Header{Name: slotName(slot) + ".pcm", Mode: 0o644, Size: int64(len(pcm))}); err != nil {
		return nil, err
	}
	if _, err := w.Write(pcm); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func voiceAudio(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	const formOverhead = 64 << 10
	r.Body = http.MaxBytesReader(w, r.Body, maxVoiceBytes+formOverhead)
	var pcm []byte
	f, _, err := r.FormFile("audio")
	if err == nil {
		defer f.Close()
		pcm, err = io.ReadAll(f)
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig) || len(pcm) > maxVoiceBytes:
		httpx.ErrorCode(w, http.StatusBadRequest, "VOICE_TOO_LONG", "audio", fmt.Sprintf("audio is longer than %d s (%d bytes)", maxVoiceSeconds, maxVoiceBytes))
	case err != nil || len(pcm) == 0 || len(pcm)%pcmSampleBytes != 0:
		httpx.ErrorCode(w, http.StatusBadRequest, "VOICE_INVALID", "audio", "audio is missing, empty or not whole 16-bit samples")
	default:
		return pcm, true
	}
	return nil, false
}

// takeSlot stores the message in a free slot of the camera. The unique index on
// busy slots decides between two sends at once, also from two companies.
func (h *Handler) takeSlot(ctx context.Context, p store.TakeVoiceSlotParams) (id int64, slot int16, err error) {
	err = db.Tx(ctx, h.pool, p.TenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		last, err := q.LastVoiceSlot(ctx, p.DashcamID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		for _, slot = range slotsAfter(last, voiceSlotMin, voiceSlotMax) {
			p.Slot = slot
			if id, err = q.TakeVoiceSlot(ctx, p); !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		return errNoVoiceSlot
	})
	return id, slot, err
}

// sendVoice godoc
//
//	@Summary		Have a dashcam play a recorded message in the cab
//	@Description	`audio` is raw PCM: 8000 Hz, 16-bit signed little-endian, mono, no header, at most 60 s (960000 bytes). The answer is the delivery to the camera; the message plays by itself after that. It is given up when the camera stays offline for 60 minutes. A camera holds one unplayed message, also from another company that linked it: 409 until that one has played, failed or expired. Needs an FMS operator, or the TMS permission `dispatch.incident.followUp`.
//	@Tags			dashcams
//	@Security		BearerAuth
//	@Accept			multipart/form-data
//	@Produce		json
//	@Param			id		path		int		true	"dashcam id"
//	@Param			audio	formData	file	true	"the recording"
//	@Success		200		{object}	dashcam.VoiceJob
//	@Failure		400		{object}	map[string]string
//	@Failure		403		{object}	map[string]string
//	@Failure		404		{object}	map[string]string
//	@Failure		409		{object}	map[string]string
//	@Failure		500		{object}	map[string]string
//	@Failure		502		{object}	map[string]string
//	@Router			/v1/dashcams/{id}/voice [post]
func (h *Handler) sendVoice(w http.ResponseWriter, r *http.Request) {
	if !mayTalk(w, r) {
		return
	}
	pcm, ok := voiceAudio(w, r)
	if !ok {
		return
	}
	deviceID, ok := h.camera(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	p := store.TakeVoiceSlotParams{TenantID: auth.EffectiveTenant(r), VssDeviceID: deviceID, CreatedByName: auth.CallerName(ctx, h.names)}
	p.DashcamID, _ = strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if id := auth.UserID(ctx); id != 0 {
		p.CreatedBy = &id
	}
	id, slot, err := h.takeSlot(ctx, p)
	if errors.Is(err, errNoVoiceSlot) {
		httpx.ErrorCode(w, http.StatusConflict, "VOICE_QUEUE_FULL", "", "the camera still has a message to play")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	// From here on the caller hanging up must not leave the slot taken.
	ctx = context.WithoutCancel(ctx)
	packageNo, jobID, err := h.issueVoice(ctx, id, slot, deviceID, auth.TelemetryActor(ctx, p.TenantID, h.names), pcm)
	if err != nil {
		h.dropVoice(ctx, p.TenantID, id, packageNo)
		telemetryError(w, err)
		return
	}
	if err := db.Tx(ctx, h.pool, p.TenantID, func(tx pgx.Tx) error {
		return store.New(tx).SetVoiceIssued(ctx, store.SetVoiceIssuedParams{ID: id, PackageNo: packageNo, IssueJobID: jobID})
	}); err != nil {
		h.dropVoice(ctx, p.TenantID, id, packageNo)
		internalError(w, err)
		return
	}
	httpx.JSON(w, http.StatusOK, VoiceJob{JobID: jobID, Status: "pending"})
}

// issueVoice uploads the message and queues its delivery. packageNo is set as
// soon as the package is on the camera platform, also when queueing then fails.
func (h *Handler) issueVoice(ctx context.Context, id int64, slot int16, deviceID, actor string, pcm []byte) (packageNo, jobID string, err error) {
	pack, err := voiceTar(slot, pcm)
	if err != nil {
		return "", "", err
	}
	if packageNo, err = h.tel.DashcamUploadVoice(ctx, fmt.Sprintf("fms-voice-%d", id), actor, pack); err != nil {
		return "", "", err
	}
	jobID, err = h.tel.DashcamIssueVoice(ctx, deviceID, packageNo, actor, voiceWait)
	return packageNo, jobID, err
}

func (h *Handler) dropVoice(ctx context.Context, tenantID, id int64, packageNo string) {
	if err := db.Tx(ctx, h.pool, tenantID, func(tx pgx.Tx) error {
		return store.New(tx).DeleteVoiceMessage(ctx, id)
	}); err != nil {
		log.Printf("dashcam voice %d: slot not freed: %v", id, err)
	}
	if packageNo == "" {
		return
	}
	if err := h.tel.DashcamDeleteVoice(ctx, packageNo); err != nil {
		log.Printf("dashcam voice %d: package %s left on the camera platform: %v", id, packageNo, err)
	}
}
