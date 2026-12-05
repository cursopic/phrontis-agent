package report

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestGp3(t *testing.T) {
	const g = 1 << 30
	s := BuildStorage([]Volume{
		{Name: "a", Namespace: "shop", Bytes: 100 * g, Type: "gp2", Class: "old"},
		{Name: "big", Namespace: "shop", Bytes: 2000 * g, Type: "gp2"},
		{Name: "free", Bytes: 100 * g, Type: "gp2"},                   // unbound: only in "delete unused", never in Gp3
		{Name: "ok", Namespace: "shop", Bytes: 1000 * g, Type: "gp2"}, // exactly 3000 IOPS: no caveat
		{Name: "g3", Bytes: 50 * g, Type: "gp3"},
		{Name: "io", Bytes: 50 * g, Type: "io2"},
		{Name: "nfs", Bytes: 50 * g},
	}, map[string]float64{"gp2": 0.12, "gp3": 0.1, "io2": 0.2})
	if len(s.Gp3) != 3 || s.Gp3[0].Name != "big" || s.Gp3[1].Name != "ok" || s.Gp3[2].Name != "a" {
		t.Fatalf("gp3 = %+v", s.Gp3)
	}
	if a := s.Gp3[2]; a.GiB != 100 || a.Class != "old" || math.Abs(a.Monthly-12) > 1e-9 || math.Abs(a.NewMonthly-10) > 1e-9 || a.CheckIOPS {
		t.Errorf("a = %+v", a)
	}
	if !s.Gp3[0].CheckIOPS || s.Gp3[1].CheckIOPS {
		t.Errorf("check IOPS only above 1000 GiB: %+v", s.Gp3)
	}
	// the saving is 20% of the two plain volumes; the 2000 GiB one is not counted
	if n, sv := s.Gp3Saving(); n != 2 || math.Abs(sv-(12-10)-(120-100)) > 1e-9 {
		t.Errorf("saving = %d %v", n, sv)
	}
}

func TestGp3NeedsBothPrices(t *testing.T) {
	const g = 1 << 30
	v := []Volume{{Name: "a", Bytes: 10 * g, Type: "gp2"}}
	for _, p := range []map[string]float64{{"gp2": 0.12}, {"gp3": 0.1}, {"gp2": 0.1, "gp3": 0.12}} {
		if s := BuildStorage(v, p); len(s.Gp3) != 0 {
			t.Errorf("prices %v gave %+v", p, s.Gp3)
		}
	}
	b, _ := json.Marshal(BuildStorage(v, nil))
	if strings.Contains(string(b), "Gp3") {
		t.Errorf("old shape changed: %s", b)
	}
}
