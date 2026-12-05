package cli

import (
	"context"
	"io"
	"testing"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

// A gp2 volume pulls in the gp3 price from the same file, even when no volume is gp3 (S105).
func TestEBSPricesLoadsGp3ForGp2(t *testing.T) {
	fp := &fakePricer{calls: map[pricing.Key]int{}}
	keys := map[string]pricing.Key{"a": {Provider: "aws", Region: "r1"}}
	got := ebsPrices(context.Background(), fp, []report.Volume{{Name: "v", Type: "gp2"}}, keys, io.Discard)
	if got["gp2"] != 0.1 || got["gp3"] != 0.1 || len(got) != 2 {
		t.Errorf("ebs prices = %v", got)
	}
	if got := ebsPrices(context.Background(), fp, []report.Volume{{Name: "v", Type: "io2"}}, keys, io.Discard); len(got) != 1 {
		t.Errorf("no gp2, no gp3 lookup: %v", got)
	}
}
