package report

import (
	"testing"
	"time"
)

func TestWindowIdleGrace(t *testing.T) {
	lb := []LoadBalancer{{Name: "a", Namespace: "shop", Kind: "classic", HasSelector: true}}
	t0 := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	var one Window
	one.AddLBs(t0, lb)
	if one.LBs(lb)[0].Idle() {
		t.Fatal("seen in 1 sample: not idle")
	}
	var short Window
	short.AddLBs(t0, lb)
	short.AddLBs(t0.Add(30*time.Minute), lb)
	if short.LBs(lb)[0].Idle() {
		t.Fatal("2 samples over 30 minutes: not idle")
	}
	var ok Window
	ok.AddLBs(t0, lb)
	ok.AddLBs(t0.Add(time.Hour), lb)
	got := ok.LBs(lb)[0]
	if !got.Idle() || got.Samples != 2 {
		t.Fatalf("2 samples over 1 hour must be idle with Samples 2, got %+v", got)
	}
}
