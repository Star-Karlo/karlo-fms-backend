//go:build integration

package alert

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/dbtest"
)

func (f fixture) openIDs(since time.Time, rest string) string {
	f.t.Helper()
	var res OpenResult
	f.read("/v1/alerts/open?since="+url.QueryEscape(since.Format(time.RFC3339Nano))+rest, &res)
	out := []int64{}
	for _, v := range res.Vehicles {
		if v.MasterDataID == "" || v.LicensePlate == "" || len(v.Alerts) == 0 {
			f.t.Fatalf("vehicle: %+v", v)
		}
		for _, a := range v.Alerts {
			out = append(out, a.ID)
		}
	}
	return fmt.Sprint(out)
}

func TestOpenAlerts(t *testing.T) {
	f, theirs := newFixture(t), newFixture(t)
	since := time.Now().Add(-time.Hour).Truncate(time.Second)
	if w := f.do(f.tms(), http.MethodGet, "/v1/alerts/open?since=2026-12-28T00:00:00Z", ""); w.Body.String() != `{"vehicles":[]}`+"\n" {
		t.Fatalf("none: %s", w.Body)
	}
	a, b := f.truck("B 1 A", "", "", nil), f.truck("B 2 B", "", "", nil)
	f.alert(a, "SOP_OVERSPEED", since.Add(-time.Microsecond))
	first := f.alert(a, "SOP_OVERSPEED", since)
	camera := f.alert(a, "DMS_PHONE", since.Add(time.Minute))
	f.alert(a, "OVERSPEED", since.Add(time.Minute)) // belongs to no event
	stop := f.alert(b, "SOP_LONG_STOP", since.Add(time.Minute))
	theirAlert := theirs.alert(theirs.truck("B 3 C", "", "", nil), "SOP_OVERSPEED", since)
	f.alert(f.id(`INSERT INTO vehicles (tenant_id, license_plate) VALUES ($1, 'B 4 D') RETURNING id`), "SOP_OVERSPEED", since)

	if got := f.openIDs(since, ""); got != fmt.Sprint([]int64{camera, first, stop}) {
		t.Fatalf("all: %s", got)
	}
	if got := f.openIDs(since, "&event_key=phone&event_key=stop"); got != fmt.Sprint([]int64{camera, stop}) {
		t.Fatalf("two events: %s", got)
	}
	f.event("stop", false, nil, nil, nil)
	if got := f.openIDs(since, ""); got != fmt.Sprint([]int64{camera, first}) {
		t.Fatalf("switched off: %s", got)
	}

	details := func() string {
		var res []DTO
		f.read(fmt.Sprintf("/v1/alerts/open/details?id=%d&id=%d&id=%d", first, camera, theirAlert), &res)
		return ids(res)
	}
	for _, c := range []struct {
		status, note string
		open         bool
	}{{"checked", "", true}, {"checked", " \n", true}, {"checked", "called", false}, {"followed_up", "", false}, {"false_alert", "", false}, {"unchecked", "", true}} {
		dbtest.Exec(t, f.pool, f.tenant, `UPDATE alerts SET check_status = $3, note = $4 WHERE tenant_id = $1 AND id = $2`, f.tenant, first, c.status, c.note)
		want := []int64{camera}
		if c.open {
			want = append(want, first)
		}
		if got := f.openIDs(since, ""); got != fmt.Sprint(want) {
			t.Errorf("%s %q: %s", c.status, c.note, got)
		}
		if got := details(); got != fmt.Sprint(want) {
			t.Errorf("details, %s %q: %s", c.status, c.note, got)
		}
	}
}

func TestOpenAlertsRefusesABadQuery(t *testing.T) {
	f := newFixture(t)
	for target, field := range map[string]string{
		"/v1/alerts/open":                                               "since",
		"/v1/alerts/open?since=2026-12-28":                              "since",
		"/v1/alerts/open?since=2026-12-28T00:00:00Z&event_key=speeding": "event_key",
		"/v1/alerts/open/details":                                       "id",
		"/v1/alerts/open/details?id=x":                                  "id",
	} {
		f.refused(f.do(f.tms(), http.MethodGet, target, ""), http.StatusBadRequest, "INVALID_QUERY", field)
	}
	many := "/v1/alerts/open/details?id=1"
	for range openMaxDetails {
		many += "&id=1"
	}
	f.refused(f.do(f.tms(), http.MethodGet, many, ""), http.StatusBadRequest, "INVALID_QUERY", "id")
	var none []json.RawMessage
	if f.read("/v1/alerts/open/details?id=1", &none); none == nil || len(none) != 0 {
		t.Fatalf("not ours: %v", none)
	}
}
