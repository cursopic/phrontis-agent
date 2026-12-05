package report

import (
	"math"
	"testing"
	"time"
)

func TestIdleLoadBalancers(t *testing.T) {
	lb := func(name string, sel bool, ready int) LoadBalancer {
		return LoadBalancer{Name: name, Namespace: "shop", Kind: "classic", HasSelector: sel, Ready: ready}
	}
	// one sample: idle, partly served, no selector, old agent (no fields)
	cur := []LoadBalancer{lb("idle", true, 0), lb("busy", true, 2), lb("noselector", false, 0), {Name: "old", Namespace: "shop", Kind: "classic"}}
	s := BuildIdleLBs(cur, map[string]float64{"classic": 0.03})
	if s == nil || len(s.Items) != 1 || s.Items[0].Name != "idle" || math.Abs(s.Monthly-21.9) > 1e-9 || s.Unpriced != 0 {
		t.Fatalf("got %+v", s)
	}
	if u := BuildIdleLBs(cur, nil); u == nil || u.Unpriced != 1 || u.Items[0].Priced {
		t.Fatalf("unpriced = %+v", u)
	}
	if BuildIdleLBs([]LoadBalancer{lb("busy", true, 1)}, nil) != nil {
		t.Fatal("no idle LB must give nil")
	}
}

func TestWindowIdleNeedsEverySample(t *testing.T) {
	lb := func(sel bool, ready int) []LoadBalancer {
		return []LoadBalancer{{Name: "a", Namespace: "shop", Kind: "classic", HasSelector: sel, Ready: ready}}
	}
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	run := func(ls ...[]LoadBalancer) []LoadBalancer {
		var w Window
		for i, l := range ls {
			w.AddLBs(t0.Add(time.Duration(i)*time.Hour), l)
		}
		return w.LBs(ls[len(ls)-1])
	}
	if run(lb(true, 0), lb(true, 1), lb(true, 0))[0].Idle() {
		t.Fatal("a load balancer with a Ready pod in any sample is not idle")
	}
	if !run(lb(true, 0), lb(true, 0))[0].Idle() {
		t.Fatal("idle in every sample must be idle")
	}
	if run(lb(false, 0), lb(true, 0))[0].Idle() {
		t.Fatal("a sample from an older agent keeps it out")
	}
}
