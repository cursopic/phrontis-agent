package report

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

func quota(ns, name string, scoped bool, hard, used map[string]string) Quota {
	q := Quota{Namespace: ns, Name: name, Scoped: scoped, Hard: map[string]resource.Quantity{}, Used: map[string]resource.Quantity{}}
	for k, v := range hard {
		q.Hard[k] = resource.MustParse(v)
	}
	for k, v := range used {
		q.Used[k] = resource.MustParse(v)
	}
	return q
}

func up(ns, w string, pods int, req, rec Resources) Rec {
	return Rec{Namespace: ns, Workload: w, Container: "c", Pods: pods, Request: req, Recommended: rec}
}

func TestMarkQuotas(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	a := map[string]string{"requests.cpu": "10", "requests.memory": "10Gi"}
	for _, tc := range []struct {
		name    string
		rec     Rec
		quotas  []Quota
		want    Resources
		blocked bool
		note    string
	}{
		{"no quota", up("a", "w", 2, r(100, 100), r(1000, 1000)), nil, r(1000, 1000), false, ""},
		{"other namespace", up("a", "w", 2, r(100, 100), r(1000, 1000)), []Quota{quota("b", "q", false, a, map[string]string{"requests.cpu": "10"})}, r(1000, 1000), false, ""},
		{"enough room", up("a", "w", 2, r(100, 100), r(1000, 1000)), []Quota{quota("a", "q", false, a, map[string]string{"requests.cpu": "1", "requests.memory": "1Gi"})}, r(1000, 1000), false, ""},
		{"capped: 2 replicas share 1000m free", up("a", "w", 2, r(100, 100), r(1000, 1000)), []Quota{quota("a", "q", false, a, map[string]string{"requests.cpu": "9", "requests.memory": "1Gi"})}, r(600, 1000), false, "Capped by ResourceQuota a/q: 1 free"},
		{"exhausted", up("a", "w", 1, r(100, 100), r(1000, 100)), []Quota{quota("a", "q", false, a, map[string]string{"requests.cpu": "10", "requests.memory": "1Gi"})}, r(100, 100), true, "Raise ResourceQuota a/q or free requests first"},
		{"over-used counts as exhausted", up("a", "w", 1, r(100, 100), r(1000, 100)), []Quota{quota("a", "q", false, a, map[string]string{"requests.cpu": "11"})}, r(100, 100), true, "Raise ResourceQuota a/q"},
		{"two quotas: the tighter one wins", up("a", "w", 1, r(100, 100), r(1000, 1000)),
			[]Quota{quota("a", "big", false, a, nil), quota("a", "tight", false, map[string]string{"cpu": "1"}, map[string]string{"cpu": "500m"})}, r(600, 1000), false, "Capped by ResourceQuota a/tight: 500m free"},
		{"limits only: requests are free", up("a", "w", 1, r(100, 100), r(1000, 1000)),
			[]Quota{quota("a", "q", false, map[string]string{"limits.cpu": "1"}, map[string]string{"limits.cpu": "1"})}, r(1000, 1000), false, ""},
		{"scopes: not checked", up("a", "w", 1, r(100, 100), r(1000, 1000)),
			[]Quota{quota("a", "q", true, a, map[string]string{"requests.cpu": "10"})}, r(1000, 1000), false, "Quota with scopes not checked"},
		{"a decrease is never touched", up("a", "w", 1, r(1000, 1000), r(100, 100)),
			[]Quota{quota("a", "q", false, a, map[string]string{"requests.cpu": "10", "requests.memory": "10Gi"})}, r(100, 100), false, ""},
	} {
		recs := []Rec{tc.rec}
		MarkQuotas(recs, tc.quotas)
		g := recs[0]
		if g.Recommended != tc.want || g.QuotaBlocked != tc.blocked || !strings.Contains(g.QuotaNote, tc.note) || tc.note == "" && g.QuotaNote != "" {
			t.Errorf("%s: got %+v blocked=%v note=%q", tc.name, g.Recommended, g.QuotaBlocked, g.QuotaNote)
		}
	}
}

func TestMarkQuotasSharedRoom(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	q := quota("a", "q", false, map[string]string{"requests.cpu": "2"}, map[string]string{"requests.cpu": "1"}) // 1000m free
	big := up("a", "big", 1, r(100, 100), r(900, 100))                                                          // +800
	oom := up("a", "oom", 1, r(100, 100), r(600, 100))                                                          // +500, smaller but OOM first
	oom.OOMKilled = true
	thr := up("a", "thr", 1, r(100, 100), r(700, 100)) // +600
	thr.Throttled = true
	recs := []Rec{big, thr, oom}
	MarkQuotas(recs, []Quota{q})
	if recs[2].Recommended.MilliCPU != 600 || recs[2].QuotaNote != "" {
		t.Errorf("OOM first, whole: %+v %q", recs[2].Recommended, recs[2].QuotaNote)
	}
	if recs[1].Recommended.MilliCPU != 600 || recs[1].QuotaNote == "" { // 1000 - 500 = 500 free: +500 of its +600
		t.Errorf("throttled second, capped: %+v %q", recs[1].Recommended, recs[1].QuotaNote)
	}
	if recs[0].Recommended.MilliCPU != 100 || !recs[0].QuotaBlocked {
		t.Errorf("the rest is blocked: %+v %v", recs[0].Recommended, recs[0].QuotaBlocked)
	}
	total := int64(0)
	for _, x := range recs {
		total += x.Recommended.MilliCPU - x.Request.MilliCPU
	}
	if total > 1000 {
		t.Errorf("the increases sum to %d, free was 1000", total)
	}
}

func TestMarkQuotasLimitsAndApply(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	// requests have room; limits.cpu has 300m free and the limit would rise from 200 to 1000
	rec := up("a", "w", 1, r(100, 100), r(1000, 100))
	rec.Limit = r(200, 0)
	q := quota("a", "q", false, map[string]string{"limits.cpu": "1"}, map[string]string{"limits.cpu": "700m"})
	recs := []Rec{rec}
	MarkQuotas(recs, []Quota{q})
	if recs[0].Recommended.MilliCPU != 500 { // limit 200 + 300 free
		t.Errorf("limit room caps the recommendation: %+v", recs[0].Recommended)
	}
	// what Apply and Open PR send is Recommended: it must stay within the free room, per replica
	rec = up("a", "w", 3, r(100, 100), r(1000, 1000))
	q = quota("a", "q", false, map[string]string{"requests.cpu": "2", "requests.memory": "2Gi"}, map[string]string{"requests.cpu": "500m", "requests.memory": "500Mi"})
	recs = []Rec{rec}
	MarkQuotas(recs, []Quota{q})
	g := recs[0].Recommended
	if (g.MilliCPU-100)*3 > 1500 || (g.MemBytes-100<<20)*3 > 1548<<20 || g.MilliCPU <= 100 {
		t.Errorf("patch exceeds free room: %+v", g)
	}
}

func TestMarkQuotasLimitRoomOnly(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	// limit room is 0: the request may rise only to the current limit (400m); that is a cap, not a block
	a := up("a", "a", 1, r(100, 100), r(1000, 100))
	a.Limit = r(400, 0)
	b := up("a", "b", 1, r(100, 100), r(900, 100))
	q := quota("a", "q", false, map[string]string{"requests.cpu": "2", "limits.cpu": "1"}, map[string]string{"requests.cpu": "0", "limits.cpu": "1"})
	recs := []Rec{a, b}
	MarkQuotas(recs, []Quota{q})
	if recs[0].Recommended.MilliCPU != 400 || recs[0].QuotaBlocked || !strings.Contains(recs[0].QuotaNote, "limit room is used up") {
		t.Errorf("a: %+v blocked=%v %q", recs[0].Recommended, recs[0].QuotaBlocked, recs[0].QuotaNote)
	}
	// b has no limit, so the limit room does not touch it; the request room (2000 - 300 taken by a) is enough
	if recs[1].Recommended.MilliCPU != 900 || recs[1].QuotaNote != "" {
		t.Errorf("b must keep its full increase: %+v %q", recs[1].Recommended, recs[1].QuotaNote)
	}
	// no increase left at all: blocked
	c := up("a", "c", 1, r(400, 100), r(1000, 100))
	c.Limit = r(400, 0)
	recs = []Rec{c}
	MarkQuotas(recs, []Quota{q})
	if !recs[0].QuotaBlocked || recs[0].Recommended.MilliCPU != 400 {
		t.Errorf("c: %+v blocked=%v", recs[0].Recommended, recs[0].QuotaBlocked)
	}
}

func TestMarkQuotasScopedAndOrder(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	recs := []Rec{up("a", "w", 1, r(100, 100), r(1000, 100))}
	MarkQuotas(recs, []Quota{quota("a", "s", true, map[string]string{"requests.cpu": "1"}, nil), quota("a", "q", false, map[string]string{"requests.cpu": "500m"}, nil)})
	if n := recs[0].QuotaNote; !strings.Contains(n, "Capped by ResourceQuota a/q") || !strings.Contains(n, "Quota with scopes not checked") {
		t.Errorf("both notes expected: %q", n)
	}
	// the same increase per replica: the one with more replicas costs more room, so it goes first
	small, big := up("a", "small", 1, r(100, 100), r(600, 100)), up("a", "big", 3, r(100, 100), r(600, 100))
	recs = []Rec{small, big}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.cpu": "1500m"}, nil)}) // 1500m: big takes 3x500
	if recs[1].Recommended.MilliCPU != 600 || recs[1].QuotaNote != "" || recs[0].Recommended.MilliCPU != 100 || !recs[0].QuotaBlocked {
		t.Errorf("big first: %+v / %+v", recs[1], recs[0])
	}
}

func TestMarkQuotasSavingBlocked(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	w := up("a", "w", 1, r(100, 100), r(1000, 1000))
	w.MonthlySaving, w.CPUSaving = -7, -4 // memory part -3
	recs := []Rec{w}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.cpu": "1"}, map[string]string{"requests.cpu": "1"})})
	g := recs[0]
	if g.CPUSaving != 0 || g.MonthlySaving != -3 || g.Recommended.MilliCPU != 100 {
		t.Errorf("blocked CPU part must be 0, memory part kept: %+v", g)
	}
	// both blocked: no saving, one sentence per distinct text
	recs = []Rec{w}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"cpu": "1", "memory": "1Gi"}, map[string]string{"cpu": "1", "memory": "1Gi"})})
	g = recs[0]
	if g.MonthlySaving != 0 || !g.QuotaBlocked {
		t.Errorf("fully blocked: %+v", g)
	}
	if n := strings.Count(g.QuotaNote, "Raise ResourceQuota a/q"); n != 1 {
		t.Errorf("sentence once, got %d: %q", n, g.QuotaNote)
	}
}

func TestMarkQuotasSavingCapped(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	w := up("a", "w", 1, r(100, 100), r(1100, 100)) // +1000m
	w.MonthlySaving, w.CPUSaving = -8, -8
	recs := []Rec{w}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.cpu": "500m"}, nil)}) // halfway
	if g := recs[0]; g.Recommended.MilliCPU != 600 || g.MonthlySaving != -4 || g.CPUSaving != -4 {
		t.Errorf("half the saving: %+v", g)
	}
	// CPU capped, memory not: the parts are independent
	w = up("a", "w", 1, r(100, 100), r(1100, 200))
	w.MonthlySaving, w.CPUSaving = -10, -8 // memory -2
	recs = []Rec{w}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.cpu": "500m"}, nil)})
	if g := recs[0]; g.CPUSaving != -4 || g.MonthlySaving != -6 {
		t.Errorf("cpu halved, memory kept: %+v", g)
	}
	// memory capped, CPU not
	recs = []Rec{w}
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.memory": "50Mi"}, nil)})
	if g := recs[0]; g.CPUSaving != -8 || g.MonthlySaving != -9 {
		t.Errorf("memory halved, cpu kept: %+v", g)
	}
}

func TestMarkQuotasSavingOrder(t *testing.T) {
	r := func(cpu, mib int64) Resources { return Resources{MilliCPU: cpu, MemBytes: mib << 20} }
	x := up("a", "x", 1, r(100, 100), r(1100, 100)) // most negative before, blocked after
	x.MonthlySaving, x.CPUSaving = -9, -9
	y := up("b", "y", 1, r(100, 100), r(200, 100))
	y.MonthlySaving, y.CPUSaving = -1, -1
	z := up("c", "z", 1, r(1000, 100), r(100, 100))
	z.MonthlySaving, z.CPUSaving = 5, 5
	recs := []Rec{z, x, y} // Build order: biggest saving first
	MarkQuotas(recs, []Quota{quota("a", "q", false, map[string]string{"requests.cpu": "1"}, map[string]string{"requests.cpu": "1"})})
	got := recs[0].Workload + recs[1].Workload + recs[2].Workload
	if got != "zxy" && got != "zyx" {
		t.Fatalf("unexpected %s", got)
	}
	if got != "zxy" { // x is now 0, y is -1: x before y
		t.Errorf("order after capping: %s, want zxy", got)
	}
}
