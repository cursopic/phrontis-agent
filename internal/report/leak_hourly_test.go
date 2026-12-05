package report

import (
	"testing"
	"time"
)

func TestWindowKeepsNoSeriesByDefault(t *testing.T) {
	var w Window
	w.Add(leakT0, []Pod{{Namespace: "a", Name: "p", Workload: "Deployment/w", Containers: []Container{{Name: "c", HasUsage: true, Usage: Resources{1, 1 << 30}}}}})
	if len(w.series) != 0 || len(w.Leaks()) != 0 {
		t.Errorf("series kept without Leak: %v", w.series)
	}
}

// The hourly series gives the same answer as the raw samples (one per 10 minutes here), restarts included.
func TestLeakHourlyMatchesRaw(t *testing.T) {
	const base = 512 << 20
	cases := map[string]func(i int) int64{
		"linear":  func(i int) int64 { return base + int64(i)*(2<<20)/6 },
		"plateau": func(i int) int64 { return base + int64(min(i, 180))*(8<<20)/6 },
		"restart": func(i int) int64 { return base + int64(i%288)*(4<<20)/6 },
		"15%":     func(i int) int64 { return base + int64(i)*(base*15/100/575) },
		"30 MiB":  func(i int) int64 { return base + int64(i)*((30<<20)/575) },
	}
	for name, mem := range cases {
		var raw []MemSample
		m := &memSeries{}
		for i := 0; i < 576; i++ {
			at := leakT0.Add(time.Duration(i) * 10 * time.Minute)
			raw = append(raw, MemSample{At: at, Bytes: mem(i)})
			m.add(at, mem(i))
		}
		d1, _, ok1 := Leak(raw)
		d2, _, ok2 := Leak(m.samples())
		if ok1 != ok2 || d1 != d2 {
			t.Errorf("%s: raw (%d, %v), hourly (%d, %v)", name, d1, ok1, d2, ok2)
		}
	}
}
