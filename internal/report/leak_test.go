package report

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"
)

var leakT0 = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// rawSeries makes hourly samples; mem gives the bytes at hour h.
func rawSeries(hours int, mem func(h int) int64) []MemSample {
	var s []MemSample
	for h := 0; h < hours; h++ {
		s = append(s, MemSample{leakT0.Add(time.Duration(h) * time.Hour), mem(h), false})
	}
	return s
}

func TestLeak(t *testing.T) {
	const base = 512 << 20
	linear := func(perHour int64) func(int) int64 { return func(h int) int64 { return base + int64(h)*perHour } }
	rnd := rand.New(rand.NewSource(1))
	for name, tc := range map[string]struct {
		s    []MemSample
		want bool
		days int
	}{
		"linear growth for 4 days": {rawSeries(96, linear(2<<20)), true, 3}, // +190 MiB, +37%
		"cache that reaches a plateau": {rawSeries(96, func(h int) int64 {
			return base + int64(min(h, 30))*8<<20
		}), false, 0},
		"growth, restart, growth": {rawSeries(96, func(h int) int64 { return base + int64(h%48)*4<<20 }), false, 0},
		"15% growth":              {rawSeries(96, linear(base*15/100/95)), false, 0},
		"noise of 5% on a plateau": {rawSeries(96, func(h int) int64 {
			return int64(float64(base) * (1 + 0.05*(rnd.Float64()*2-1)))
		}), false, 0},
		"30 MiB growth":   {rawSeries(96, linear(int64(30<<20)/95)), false, 0},
		"under 72 hours":  {rawSeries(60, linear(4<<20)), false, 0},
		"gap of two days": {append(rawSeries(30, linear(4<<20)), rawSeries(96, linear(4<<20))[80:]...), false, 0},
		"no samples":      {nil, false, 0},
	} {
		days, pct, ok := Leak(tc.s)
		if ok != tc.want || days != tc.days || (ok && pct < 20) {
			t.Errorf("%s: got days=%d pct=%.0f ok=%v, want ok=%v days=%d", name, days, pct, ok, tc.want, tc.days)
		}
	}
}

func TestLeakWindowAndExplain(t *testing.T) {
	w := Window{Leak: true}
	for h := 0; h < 96; h++ {
		at := leakT0.Add(time.Duration(h) * time.Hour)
		grow := Container{Name: "app", HasUsage: true, Usage: Resources{100, 512<<20 + int64(h)*2<<20}}
		flat := Container{Name: "app", HasUsage: true, Usage: Resources{100, 512 << 20}}
		w.Add(at, []Pod{
			{Namespace: "shop", Name: "web-1", Workload: "Deployment/web", Containers: []Container{grow}},
			{Namespace: "shop", Name: "web-2", Workload: "Deployment/web", Containers: []Container{flat}}, // the other replica does not hide it
			{Namespace: "shop", Name: "db-0", Workload: "StatefulSet/db", Containers: []Container{flat}},
		})
	}
	leaks := w.Leaks()
	if len(leaks) != 1 || leaks[0].Workload != "Deployment/web" || leaks[0].Days != 3 {
		t.Fatalf("leaks = %+v", leaks)
	}
	r := Build(nil, w.Pods(), Prices{})
	risks := AddLeaks(Risks(w.Pods(), nil), r.Recs, leaks)
	if len(risks) != 1 || risks[0].Kind != "leak" || !strings.HasPrefix(risks[0].Detail, "memory grew 3 days in a row, +37%, suspected leak") {
		t.Fatalf("risks = %+v", risks)
	}
	ExplainAll(r.Recs, true, 96*time.Hour)
	const clause = "memory still growing, a larger request may hide a leak"
	for _, x := range r.Recs {
		if got := strings.Contains(x.Explanation, clause); got != (x.Workload == "Deployment/web") {
			t.Errorf("%s: explanation %q", x.Workload, x.Explanation)
		}
	}
}

func TestNoLeakReportUnchanged(t *testing.T) {
	r := Build(nil, []Pod{{Namespace: "a", Workload: "Deployment/w", Containers: []Container{{Name: "c", HasUsage: true, Usage: Resources{100, 600 << 20}}}}}, Prices{})
	risks := AddLeaks(r.Risks, r.Recs, nil)
	ExplainAll(r.Recs, true, 7*24*time.Hour)
	after, _ := json.Marshal(r)
	if risks != nil || strings.Contains(string(after), "MemGrowing") || strings.Contains(string(after), "leak") {
		t.Errorf("a report without a leak changed: %s", after)
	}
}
