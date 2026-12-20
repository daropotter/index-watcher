package config

import (
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want Size
	}{
		{"0", 0},
		{"4096", 4096},
		{"  12  ", 12},
		{"1B", 1},
		{"1b", 1},
		{"1K", 1 << 10},
		{"1KiB", 1 << 10},
		{"1kib", 1 << 10},
		{"2M", 2 << 20},
		{"1.5GiB", 3 << 29},
		{"1G", 1 << 30},
		{"1T", 1 << 40},
		{"1TiB", 1 << 40},
		{"1KB", 1000},
		{"10MB", 10_000_000},
		{"1.5GB", 1_500_000_000},
		{"2TB", 2_000_000_000_000},
		{"10 MB", 10_000_000},
		{".5K", 512},
		{"1.0001K", 1024},
	}
	for _, tc := range cases {
		got, err := ParseSize(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", " ", "abc", "K", "-1", "-1K", "1e3", "1..2", "1XB", "1 K B", "99999999999T", "NaN"} {
		if v, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) = %d, want error", bad, v)
		}
	}
}

func TestParseSizeOverflowBoundary(t *testing.T) {
	// 2^63 bytes does not fit into an int64.
	v, err := ParseSize("8388608T")
	if err == nil {
		t.Fatalf("ParseSize(2^63) = %d, want error", v)
	}
	if v, err := ParseSize("8191P"); err != nil || v <= 0 || int64(v) > math.MaxInt64 {
		t.Errorf("ParseSize(8191P) = %d, %v", v, err)
	}
}

func TestFormatSize(t *testing.T) {
	cases := map[int64]string{
		0:          "0",
		1:          "1",
		1000:       "1000",
		1023:       "1023",
		1024:       "1KiB",
		1536:       "1536",
		100 << 20:  "100MiB",
		3 << 30:    "3GiB",
		1 << 40:    "1TiB",
		1 << 50:    "1PiB",
		2048 << 50: "2048PiB",
	}
	for n, want := range cases {
		if got := FormatSize(n); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", n, got, want)
		}
		// Round trip.
		back, err := ParseSize(FormatSize(n))
		if err != nil || int64(back) != n {
			t.Errorf("ParseSize(FormatSize(%d)) = %d, %v", n, back, err)
		}
	}
}

func TestSizeUnmarshalTOML(t *testing.T) {
	var s Size
	for in, want := range map[any]Size{int64(10): 10, float64(2048): 2048, "1KiB": 1024} {
		if err := s.UnmarshalTOML(in); err != nil || s != want {
			t.Errorf("UnmarshalTOML(%v) = %d, %v", in, s, err)
		}
	}
	for _, bad := range []any{int64(-1), float64(-0.5), "x", true, nil} {
		if err := s.UnmarshalTOML(bad); err == nil {
			t.Errorf("UnmarshalTOML(%v) succeeded", bad)
		}
	}
	b, err := Size(1 << 20).MarshalText()
	if err != nil || string(b) != "1MiB" {
		t.Errorf("MarshalText = %q, %v", b, err)
	}
}

func TestParseDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{" 0 ", 0},
		{"15m", 15 * time.Minute},
		{"2h30m", 150 * time.Minute},
		{"7d", 7 * 24 * time.Hour},
		{"1.5d", 36 * time.Hour},
		{"2w", 14 * 24 * time.Hour},
		{"1w2d3h", (7*24 + 2*24 + 3) * time.Hour},
		{"1d12h", 36 * time.Hour},
		{"500ms", 500 * time.Millisecond},
		{"1.5s", 1500 * time.Millisecond},
		{"10s", 10 * time.Second},
	}
	for _, tc := range cases {
		got, err := ParseDuration(tc.in)
		if err != nil || got.D() != tc.want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", tc.in, got.D(), err, tc.want)
		}
	}
	for _, bad := range []string{"10", "-5m", "5 minutes", "1x", "5m3", "d", ".d5", "1y"} {
		if v, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) = %v, want error", bad, v.D())
		}
	}
}

func TestDurationString(t *testing.T) {
	cases := map[time.Duration]string{
		0:                       "0",
		15 * time.Minute:        "15m",
		90 * time.Minute:        "1h30m",
		2 * time.Hour:           "2h",
		25 * time.Hour:          "25h",
		24 * time.Hour:          "1d",
		3 * 24 * time.Hour:      "3d",
		14 * 24 * time.Hour:     "2w",
		1500 * time.Millisecond: "1.5s",
		10 * time.Millisecond:   "10ms",
		5 * time.Second:         "5s",
	}
	for d, want := range cases {
		if got := Duration(d).String(); got != want {
			t.Errorf("Duration(%v).String() = %q, want %q", d, got, want)
		}
	}
}

// Every duration must survive String -> ParseDuration, otherwise Save writes
// a configuration that Load rejects.
func TestDurationRoundTrip(t *testing.T) {
	for _, d := range []time.Duration{time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second,
		70 * time.Second, 90 * time.Minute, 36 * time.Hour, 1500 * time.Millisecond, 9 * 24 * time.Hour} {
		s := Duration(d).String()
		back, err := ParseDuration(s)
		if err != nil || back.D() != d {
			t.Errorf("Duration(%v) -> %q -> %v, %v", d, s, back.D(), err)
		}
	}
}

func TestDurationTOMLRoundTripViaSave(t *testing.T) {
	c := Default()
	c.Scan.LocalInterval = Duration(36 * time.Hour)
	si := Duration(45 * time.Minute)
	c.Trees = []Tree{{Path: "/x", ScanInterval: &si}}
	p := filepath.Join(t.TempDir(), "c.toml")
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.Scan.LocalInterval.D() != 36*time.Hour || got.Trees[0].ScanInterval.D() != 45*time.Minute {
		t.Errorf("got %+v", got.Scan)
	}
}
