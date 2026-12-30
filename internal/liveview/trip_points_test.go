package liveview

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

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

func emptyPoints(t *testing.T, n int) []byte {
	return zipped(t, func(w io.Writer) error {
		_, err := io.WriteString(w, "["+strings.Repeat("{},", n-1)+"{}]")
		return err
	})
}

func TestDecodePointsLimits(t *testing.T) {
	at := tripStart
	end := at.Add(maxPointsWindow + fuelLookback)
	text := func(s string) []byte {
		return zipped(t, func(w io.Writer) error { _, err := io.WriteString(w, s); return err })
	}
	many := func(n int) []byte {
		one := `{"time":"` + at.Format(time.RFC3339) + `"}`
		return text("[" + strings.Repeat(one+",", n-1) + one + "]")
	}
	metadata := func(size int) []byte {
		return text(`[{"time":"` + at.Format(time.RFC3339) + `","metadata":{"a":"` + strings.Repeat("x", size-len(`{"a":""}`)) + `"}}]`)
	}
	// The most a tracker with a point every 10 seconds sends in 30 days and 12 hours.
	month := make([]telemetry.Position, 0, 263521)
	for p := at; !p.After(end); p = p.Add(10 * time.Second) {
		month = append(month, telemetry.Position{Time: p})
	}

	for _, c := range []struct {
		name string
		body []byte
		n    int
		err  error
	}{
		{"a point every 10 seconds for the longest period", zippedPoints(t, month), 263521, nil},
		{"the most points", many(telemetry.MaxRawPoints), telemetry.MaxRawPoints, nil},
		{"one point too many", many(telemetry.MaxRawPoints + 1), 0, errPointsTooLarge},
		{"the largest metadata", metadata(maxPointMetadata), 1, nil},
		{"metadata too large", metadata(maxPointMetadata + 1), 0, errPointsTooLarge},
	} {
		got, err := decodePoints(c.body, at, end)
		if len(got) != c.n || !errors.Is(err, c.err) {
			t.Errorf("%s: %d points, %v, want %d, %v", c.name, len(got), err, c.n, c.err)
		}
	}
	for _, body := range []string{"[" + strings.Repeat("[", 20000), `[{"metadata":` + strings.Repeat("[", 20000), `{}`, `[1]`, `[{}`, ``} {
		if got, err := decodePoints(text(body), at, end); err == nil {
			t.Errorf("%.20q: %d points and no error", body, len(got))
		}
	}
}

func TestRefusedPointsTakeLittleMemory(t *testing.T) {
	const most = 64 << 20 // the list of 2 million points alone would be over 400 MB
	body := emptyPoints(t, 2_000_000)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := decodePoints(body, tripStart, tripStart)
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; !errors.Is(err, errPointsTooLarge) || used > most {
		t.Errorf("%v after %d MB, want a refusal within %d MB", err, used>>20, most>>20)
	}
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
