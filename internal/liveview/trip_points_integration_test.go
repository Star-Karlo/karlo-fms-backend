//go:build integration

package liveview

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/dbtest"
	"github.com/karlo/fms-backend/internal/telemetry"
)

func zipped(t *testing.T, write func(io.Writer) error) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if err := write(zw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zippedPoints(t *testing.T, points []telemetry.Position) []byte {
	return zipped(t, func(w io.Writer) error { return json.NewEncoder(w).Encode(points) })
}

func (s *tripServer) post(tid int64, imei string, from, to time.Time, body []byte) (int, string) {
	s.reads = nil
	q := url.Values{"from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
	req := httptest.NewRequest(http.MethodPost, "/v1/integration/vehicles/"+imei+"/trip?"+q.Encode(), bytes.NewReader(body))
	req.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req.WithContext(auth.WithClaims(req.Context(), &auth.Claims{TenantID: tid, Role: auth.RoleOperator})))
	return w.Code, w.Body.String()
}

func TestTripOfPointsEqualsTheTripRouteIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, id, imei := tripTenant(t, pool, "trip points")
	for _, c := range tripCases(t) {
		dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = $2 WHERE id = $1`, id, c.tank)
		s := newTripServer(t, pool, 36500, roads(t, 40))
		s.points = c.points
		wantCode, want := s.get(tid, imei, c.from, c.to)

		sent := []telemetry.Position{}
		for _, p := range c.points {
			if !p.Time.Before(c.from.Add(-fuelLookback)) && !p.Time.After(c.to) {
				sent = append(sent, p)
			}
		}
		code, got := s.post(tid, imei, c.from, c.to, zippedPoints(t, sent))
		if wantCode != http.StatusOK || code != wantCode || got != want {
			t.Errorf("%s: %d %.300s, want %d %.300s", c.name, code, got, wantCode, want)
		}
		if len(s.reads) != 0 {
			t.Errorf("%s: GPS was read %d times", c.name, len(s.reads))
		}
	}
}

func TestTripOfPointsRefusesIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, vehicle, imei := tripTenant(t, pool, "trip points refused")
	other, _, otherIMEI := tripTenant(t, pool, "trip points other")
	s := newTripServer(t, pool, 7, nil)
	from, to := tripStart, tripStart.Add(time.Hour)
	points := tripOf(tripPart{30, time.Minute, true, 40, 0, 50, 0})
	body := zippedPoints(t, points)
	late := append([]telemetry.Position{}, points...)
	late[3], late[4] = late[4], late[3]
	spaces := zipped(t, func(w io.Writer) error {
		_, err := io.CopyN(w, blank{}, maxTripPoints+2)
		return err
	})

	for _, c := range []struct {
		name     string
		tid      int64
		imei     string
		from, to time.Time
		body     []byte
		code     int
	}{
		{"own tracker", tid, imei, from, to, body, 200},
		{"no points", tid, imei, from, to, zippedPoints(t, []telemetry.Position{}), 200},
		{"tracker of another company", tid, otherIMEI, from, to, body, 404},
		{"the other way around", other, imei, from, to, body, 404},
		{"unknown tracker", tid, "NOBODY", from, to, body, 404},
		{"30 days", tid, imei, from, from.Add(30 * 24 * time.Hour), body, 200},
		{"longer than 30 days", tid, imei, from, from.Add(30*24*time.Hour + time.Second), body, 400},
		{"points outside the period", tid, imei, from.Add(24 * time.Hour), to.Add(24 * time.Hour), body, 400},
		{"points out of order", tid, imei, from, to, zippedPoints(t, late), 400},
		{"not gzip", tid, imei, from, to, []byte(`[]`), 400},
		{"over 8 MB compressed", tid, imei, from, to, make([]byte, maxTripBody+1), 413},
		{"over 64 MB of JSON", tid, imei, from, to, spaces, 413},
	} {
		if code, got := s.post(c.tid, c.imei, c.from, c.to, c.body); code != c.code || len(s.reads) != 0 {
			t.Errorf("%s: %d %.200s, want %d", c.name, code, got, c.code)
		}
	}

	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET tracker_id = NULL WHERE id = $1`, vehicle)
	if code, got := s.post(tid, imei, from, to, body); code != http.StatusOK {
		t.Errorf("a tracker taken off the truck: %d %.200s", code, got)
	}
	dbtest.Exec(t, pool, tid, `UPDATE trackers SET is_demo = true`)
	if code, _ := s.post(tid, imei, from, to, body); code != http.StatusNotFound {
		t.Errorf("a demo copy: %d", code)
	}
}

type blank struct{}

func (blank) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func BenchmarkTripOfAWeekOfPoints(b *testing.B) {
	const n = 64800
	at := tripStart
	points := make([]telemetry.Position, n)
	for i := range points {
		lat, lon, speed, on := -7.0+float64(i)*1e-5, 110.0+float64(i)*1e-5, 40.0, true
		points[i] = telemetry.Position{IMEI: "860000000000000", Time: at.Add(time.Duration(i) * 10 * time.Second), Lat: &lat, Lon: &lon, Speed: &speed,
			Ignition: &on, Jalan: "Jalan Tol Surabaya", Kecamatan: "Gempol", Kota: "Surabaya", Provinsi: "Jawa Timur",
			Metadata: json.RawMessage(`{"Fuel Level (CAN)":28,"Fuel Consumed (counted)":50861,"Movement":1,"GSM Signal":4,"External Voltage":27431,"Battery Voltage":4012,"HDOP":0.8,"Satellites":14,"Total Odometer":123456789}`)}
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_ = json.NewEncoder(zw).Encode(points)
	_ = zw.Close()
	b.ReportMetric(float64(buf.Len())/1e6, "MB-gzip")
	b.ReportAllocs()
	for b.Loop() {
		got, err := decodePoints(buf.Bytes(), at, at.Add(8*24*time.Hour))
		if err != nil || len(got) != n {
			b.Fatal(err, len(got))
		}
	}
}

func TestTripOfNineDaysCountsAStopAndARefuelOnceIntegration(t *testing.T) {
	pool := dbtest.Open(t)
	tid, id, imei := tripTenant(t, pool, "trip of nine days")
	dbtest.Exec(t, pool, tid, `UPDATE vehicles SET fuel_tank_liters = 200 WHERE id = $1`, id)
	s := newTripServer(t, pool, 7, nil)
	week := 7 * 24 * 60
	points := tripOf(
		tripPart{week - 360, time.Minute, true, 20, 0, 40, 0},
		tripPart{360, time.Minute, false, 0, 0, 40, 0},
		tripPart{360, time.Minute, false, 0, 0, 80, 0},
		tripPart{2*24*60 - 360, time.Minute, true, 20, 0, 80, 0},
	)
	code, body := s.post(tid, imei, tripStart, tripStart.Add(9*24*time.Hour), zippedPoints(t, points))
	var got Trip
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %.300s", code, body)
	}
	if len(got.Stops) != 1 || got.Stops[0].DwellMin < 715 || len(got.Refuels) != 1 {
		t.Errorf("stops %+v refuels %+v, want one of each", got.Stops, got.Refuels)
	}
}
