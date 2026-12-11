package httpx

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseTime(t *testing.T) {
	nov1WIB := time.Date(2026, 11, 1, 0, 0, 0, 0, wib)
	cases := []struct {
		name string
		in   string
		want time.Time
	}{
		{"rfc3339 offset", "2026-11-01T00:00:00+07:00", nov1WIB},
		{"rfc3339 utc", "2026-10-31T17:00:00Z", nov1WIB},
		{"fractional seconds", "2026-11-01T00:00:00.123456+07:00", nov1WIB.Add(123456 * time.Microsecond)},
		{"plus decoded to space", "2026-11-01T00:00:00 07:00", nov1WIB},
		{"plus decoded to space, fractional", "2026-11-01T00:00:00.5 07:00", nov1WIB.Add(500 * time.Millisecond)},
		{"encoded twice", "2026-11-01T00:00:00%2B07:00", nov1WIB},
		{"offset without colon", "2026-11-01T00:00:00+0700", nov1WIB},
		{"space for T", "2026-11-01 00:00:00+07:00", nov1WIB},
		{"negative offset", "2026-10-31T12:00:00-05:00", nov1WIB},
		{"no zone is WIB", "2026-11-01T00:00:00", nov1WIB},
		{"no zone, space for T", "2026-11-01 00:00:00", nov1WIB},
		{"no zone, no seconds is not an offset", "2026-11-01 00:00", nov1WIB},
		{"date only is midnight WIB", "2026-11-01", nov1WIB},
		{"surrounding spaces", " 2026-11-01T00:00:00+07:00 ", nov1WIB},
	}
	for _, c := range cases {
		got, err := ParseTime(c.in)
		if err != nil {
			t.Errorf("%s: ParseTime(%q) error %v", c.name, c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("%s: ParseTime(%q) = %v, want %v", c.name, c.in, got, c.want)
		}
	}

	for _, in := range []string{"", "garbage", "01/11/2026", "1730419200", "2026-13-01", "2026-11-01T00:00:00 99"} {
		if _, err := ParseTime(in); err == nil || !strings.Contains(err.Error(), "e.g. 2026-11-01T00:00:00+07:00") {
			t.Errorf("ParseTime(%q) error = %v, want one with an example", in, err)
		}
	}
}

// The query string a script builds with an unencoded "+", as the server
// receives it, must give the same window as the encoded one.
func TestParseRangeRawPlus(t *testing.T) {
	enc, _ := url.ParseQuery("from=2026-11-01T00:00:00%2B07:00&to=2026-12-01T00:00:00%2B07:00")
	raw, _ := url.ParseQuery("from=2026-11-01T00:00:00+07:00&to=2026-12-01T00:00:00+07:00")
	ef, et, err1 := ParseRange(enc)
	rf, rt, err2 := ParseRange(raw)
	if err1 != nil || err2 != nil {
		t.Fatalf("errors: %v, %v", err1, err2)
	}
	if !ef.Equal(rf) || !et.Equal(rt) {
		t.Fatalf("raw + gave %v..%v, encoded gave %v..%v", rf, rt, ef, et)
	}

	bad, _ := url.ParseQuery("from=2026-11-01&to=nope")
	if _, _, err := ParseRange(bad); err == nil || !strings.HasPrefix(err.Error(), "to: ") {
		t.Fatalf("error = %v, want one naming to", err)
	}
}
