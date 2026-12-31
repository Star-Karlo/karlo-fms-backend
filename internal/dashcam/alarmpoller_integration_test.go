//go:build integration

package dashcam

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

// feed answers like telemetry's alarm list: after since, from a time on, by id.
func feed(t *testing.T, alarms *[]telemetry.DashcamAlarm) *telemetry.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		limit, _ := strconv.Atoi(q.Get("limit"))
		from, _ := time.Parse(time.RFC3339, q.Get("from"))
		out := []telemetry.DashcamAlarm{}
		for _, a := range *alarms {
			if at, _ := time.Parse(time.RFC3339, a.OccurredAt); a.ID > since && !at.Before(from) && len(out) < limit {
				out = append(out, a)
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return telemetry.NewClient(srv.URL, "", 5*time.Second)
}

func TestPollerAlertsOnlyForNewAlarmsIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	ago := func(d time.Duration) string { return time.Now().Add(-d).Format(time.RFC3339) }
	for name, c := range map[string]struct {
		stored int
		age    time.Duration
	}{
		"nothing stored":                 {0, 0},
		"more than two pages of alarms":  {2*alarmPage + 1, time.Hour},
		"exactly one page of alarms":     {alarmPage, time.Hour},
		"only alarms from two weeks ago": {3, 14 * 24 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFleet(t, pool, "poller "+name)
			alarms := []telemetry.DashcamAlarm{}
			add := func(age time.Duration) {
				alarms = append(alarms, telemetry.DashcamAlarm{ID: int64(len(alarms) + 1), DeviceID: f.device, Code: 116, OccurredAt: ago(age)})
			}
			for range c.stored {
				add(c.age)
			}
			p := NewAlarmPoller(pool, feed(t, &alarms), nil)
			check := func(when string, want int) {
				t.Helper()
				if err := p.tick(context.Background()); err != nil {
					t.Fatal(err)
				}
				if n := dbCount(t, pool, f.tenant, `SELECT count(*) FROM alerts`); n != want {
					t.Fatalf("%s: %d alerts, want %d", when, n, want)
				}
			}
			check("first poll", 0)
			check("nothing new", 0)
			add(0)
			check("one new alarm", 1)
			check("the same alarm again", 1)
		})
	}
}
