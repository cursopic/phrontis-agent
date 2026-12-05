package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/cursopic/phrontis/internal/pricing"
)

// regionFake prices g5.12xlarge per AWS region; a region missing from the map does not sell it, "eu-west-1" fails.
type regionFake struct {
	fakePricer
	prices map[string]float64
	bulk   float64 // the report's own price for the current region; 0 = same as the feed
	calls  int
}

func (f *regionFake) Hourly(_ context.Context, k pricing.Key) (float64, string, error) {
	if f.bulk > 0 {
		return f.bulk, "fake", nil
	}
	return f.prices[k.Region], "fake", nil
}

func (f *regionFake) RegionHourly(_ context.Context, k pricing.Key) (float64, error) {
	f.calls++
	if k.Region == "eu-west-1" {
		return 0, errors.New("feed down")
	}
	if p, ok := f.prices[k.Region]; ok && !k.Spot {
		return p, nil
	}
	return 0, pricing.ErrNotSold
}

func TestBuildCheaperRegion(t *testing.T) {
	f := &regionFake{prices: map[string]float64{"eu-central-1": 8.718, "eu-north-1": 6.01593, "us-east-1": 1}}
	keys := map[string]pricing.Key{
		"n1":   {Provider: "aws", Region: "eu-central-1", Type: "g5.12xlarge"},
		"n2":   {Provider: "aws", Region: "eu-central-1", Type: "g5.12xlarge"},
		"spot": {Provider: "aws", Region: "eu-central-1", Type: "g5.12xlarge", Spot: true},
		"oci":  {Provider: "oci", Region: "eu-frankfurt-1", Type: "VM.Standard.E4.Flex"},
		"gcp":  {Provider: "gcp", Region: "europe-west1", Type: "n2-standard-4"},
	}
	var warn bytes.Buffer
	got := buildCheaperRegion(context.Background(), f, keys, &warn)
	if len(got) != 1 || got[0].To != "eu-north-1" || got[0].Nodes != 2 || got[0].From != "eu-central-1" {
		t.Fatalf("got %+v", got)
	}
	if got[0].Monthly < 3945 || got[0].Monthly > 3946 { // (8.718 - 6.01593) * 2 * 730
		t.Errorf("monthly %v", got[0].Monthly)
	}
	if n := bytes.Count(warn.Bytes(), []byte("eu-west-1")); n != 1 {
		t.Errorf("want one warning for the failed region, got %q", warn.String())
	}
	if buildCheaperRegion(context.Background(), nil, keys, &warn) != nil || buildCheaperRegion(context.Background(), &fakePricer{}, keys, &warn) != nil {
		t.Error("no region pricer: no rows")
	}
}

func TestCheaperRegionDropsTypeWhenFeedDisagrees(t *testing.T) {
	keys := map[string]pricing.Key{"n1": {Provider: "aws", Region: "eu-central-1", Type: "g5.12xlarge"}}
	prices := map[string]float64{"eu-central-1": 8.718, "eu-north-1": 6.01593}
	var warn bytes.Buffer
	if got := buildCheaperRegion(context.Background(), &regionFake{prices: prices, bulk: 8.718 * 1.02}, keys, &warn); len(got) != 0 || !bytes.Contains(warn.Bytes(), []byte("do not match")) {
		t.Errorf("2%% apart must give no row and a warning: %+v %q", got, warn.String())
	}
	if got := buildCheaperRegion(context.Background(), &regionFake{prices: prices, bulk: 8.718 * 1.005}, keys, &warn); len(got) != 1 {
		t.Errorf("0.5%% apart is fine: %+v", got)
	}
}

func TestCheaperRegionCapsLookups(t *testing.T) {
	keys := map[string]pricing.Key{}
	for i := 0; i < 30; i++ {
		keys[fmt.Sprint("n", i)] = pricing.Key{Provider: "aws", Region: "eu-central-1", Type: fmt.Sprint("t", i)}
	}
	f := &regionFake{prices: map[string]float64{"eu-central-1": 1}}
	var warn bytes.Buffer
	buildCheaperRegion(context.Background(), f, keys, &warn)
	if f.calls != maxRegionLookups || bytes.Count(warn.Bytes(), []byte("stopped after")) != 1 {
		t.Errorf("calls %d, warnings %q", f.calls, warn.String())
	}
}
