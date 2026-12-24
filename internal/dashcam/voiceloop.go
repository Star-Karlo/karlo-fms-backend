package dashcam

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/store"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// VoiceLoop plays recorded messages once their camera has received them. The
// telemetry service sends a play command without waiting for the delivery, and
// played too early the slot still holds the message before it.
type VoiceLoop struct {
	pool  *db.Pool
	tel   *telemetry.Client
	every time.Duration
}

// NewVoiceLoop builds the loop. 30s is how often the telemetry service itself
// sends queued commands.
func NewVoiceLoop(pool *db.Pool, tel *telemetry.Client) *VoiceLoop {
	return &VoiceLoop{pool: pool, tel: tel, every: 30 * time.Second}
}

// Run works until ctx is cancelled.
func (l *VoiceLoop) Run(ctx context.Context) {
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := l.tick(ctx); err != nil {
				log.Printf("dashcam voice loop: %v", err)
			}
		}
	}
}

func (l *VoiceLoop) tick(ctx context.Context) error {
	tenants, err := tenantIDs(ctx, l.pool)
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		var open []int64
		if err := db.Tx(ctx, l.pool, tenant, func(tx pgx.Tx) error {
			q := store.New(tx)
			if err := q.DeleteOldVoiceMessages(ctx); err != nil {
				return err
			}
			open, err = q.ListOpenVoiceMessages(ctx)
			return err
		}); err != nil {
			log.Printf("dashcam voice loop: tenant %d: %v", tenant, err)
			continue
		}
		for _, id := range open {
			if err := l.advance(ctx, tenant, id); err != nil {
				log.Printf("dashcam voice loop: message %d: %v", id, err)
			}
		}
	}
	return nil
}

// advance moves one message on when its current job has ended. The row stays
// locked meanwhile: two copies of FMS overlap during a deploy, and the message
// would play twice.
func (l *VoiceLoop) advance(ctx context.Context, tenant, id int64) error {
	var done string // the package of a message that has ended
	err := db.Tx(ctx, l.pool, tenant, func(tx pgx.Tx) error {
		q := store.New(tx)
		m, err := q.LockOpenVoiceMessage(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // the other copy has it, or it was removed
		}
		if err != nil {
			return err
		}
		job := m.IssueJobID
		if m.Status == "playing" {
			job = m.PlayJobID
		}
		state, err := l.jobState(ctx, job)
		if err != nil {
			return err
		}
		next := store.SetVoiceStatusParams{ID: id, Status: state}
		switch {
		case state == "done" && m.Status == "delivering":
			play, err := l.tel.DashcamPlayVoice(ctx, m.VssDeviceID, slotName(m.Slot), fmt.Sprintf("fms:voice-message:%d", id), voiceWait)
			if err != nil {
				return err
			}
			next.Status, next.PlayJobID = "playing", &play
		case state == "done", state == "failed", state == "expired":
			if m.PackageNo != nil {
				done = *m.PackageNo
			}
		default:
			return nil // still on its way
		}
		return q.SetVoiceStatus(ctx, next)
	})
	if err != nil || done == "" {
		return err
	}
	if err := l.tel.DashcamDeleteVoice(ctx, done); err != nil {
		return fmt.Errorf("package %s left on the camera platform: %w", done, err)
	}
	return nil
}

// jobState is the state of the job's one camera. A job the telemetry service no
// longer knows has failed: waiting for it would keep the slot taken.
func (l *VoiceLoop) jobState(ctx context.Context, jobID *string) (string, error) {
	if jobID == nil {
		return "failed", nil
	}
	job, err := l.tel.DashcamControlJob(ctx, *jobID)
	var se *telemetry.StatusError
	switch {
	case errors.As(err, &se) && se.Code == http.StatusNotFound:
		return "failed", nil
	case err != nil:
		return "", err
	case len(job.Targets) == 0:
		return "failed", nil
	}
	return job.Targets[0].Status, nil
}
