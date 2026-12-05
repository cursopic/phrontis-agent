package report

import (
	"math"
	"testing"
)

func TestBuildCheaperRegion(t *testing.T) {
	// g5.12xlarge: Frankfurt 8.718, Stockholm 6.016 (31% cheaper); then the 10%, other jurisdiction, not-sold and no-table cases.
	cur := RegionPrice{"eu-central-1", 8.718, 0}
	cases := []struct {
		name   string
		in     RegionInput
		wantTo string
	}{
		{"31% cheaper", RegionInput{"aws", "g5.12xlarge", 2, cur, []RegionPrice{{"eu-north-1", 6.01593, 0}, {"eu-west-1", 8.0, 0}}}, "eu-north-1"},
		{"10% is below the threshold", RegionInput{"aws", "m5.large", 3, RegionPrice{"eu-central-1", 0.1, 0}, []RegionPrice{{"eu-north-1", 0.09, 0}}}, ""},
		{"other jurisdiction", RegionInput{"aws", "g5.12xlarge", 2, cur, []RegionPrice{{"us-east-1", 5.672, 0}}}, ""},
		{"UK is not EU", RegionInput{"aws", "g5.12xlarge", 2, cur, []RegionPrice{{"eu-west-2", 1, 0}}}, ""},
		{"not sold in the target", RegionInput{"aws", "g5.12xlarge", 2, cur, []RegionPrice{{"eu-north-1", 0, 0}}}, ""},
		{"unknown current region", RegionInput{"aws", "m5.large", 1, RegionPrice{"mars-1", 1, 0}, []RegionPrice{{"eu-north-1", 0.1, 0}}}, ""},
		{"oci has no table", RegionInput{"oci", "VM.Standard.E4.Flex", 1, RegionPrice{"eu-frankfurt-1", 1, 0}, []RegionPrice{{"eu-amsterdam-1", 0.1, 0}}}, ""},
		{"gcp UK is not EU", RegionInput{"gcp", "n2-standard-4", 1, RegionPrice{"europe-west1", 1, 0}, []RegionPrice{{"europe-west2", 0.1, 0}}}, ""},
	}
	for _, c := range cases {
		got := BuildCheaperRegion([]RegionInput{c.in})
		if c.wantTo == "" {
			if len(got) != 0 {
				t.Errorf("%s: want no row, got %+v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].To != c.wantTo {
			t.Fatalf("%s: got %+v", c.name, got)
		}
		m := got[0]
		if math.Abs(m.Percent-30.99) > 0.05 || math.Abs(m.Monthly-(8.718-6.01593)*2*730) > 1e-6 || m.URL != "https://aws.amazon.com/ec2/pricing/on-demand/" {
			t.Errorf("%s: %+v", c.name, m)
		}
	}
}

func TestBuildCheaperRegionSpotNeedsBothSides(t *testing.T) {
	in := RegionInput{"azure", "Standard_D4s_v5", 1, RegionPrice{"westeurope", 0.23, 0.0425}, []RegionPrice{{"swedencentral", 0.1, 0.03}}}
	if m := BuildCheaperRegion([]RegionInput{in}); len(m) != 1 || m[0].FromSpot != 0.0425 || m[0].ToSpot != 0.03 {
		t.Errorf("%+v", m)
	}
	in.Others[0].Spot = 0
	if m := BuildCheaperRegion([]RegionInput{in}); len(m) != 1 || m[0].FromSpot != 0 || m[0].ToSpot != 0 {
		t.Errorf("%+v", m)
	}
}

func TestJurisdictionRegions(t *testing.T) {
	for _, r := range JurisdictionRegions("aws", "eu-central-1") {
		if !SameJurisdiction("aws", "eu-central-1", r) || r == "eu-central-1" || r == "eu-west-2" || r == "eu-central-2" {
			t.Errorf("bad region %s", r)
		}
	}
	if len(JurisdictionRegions("aws", "eu-central-1")) != 5 || len(JurisdictionRegions("aws", "eu-west-2")) != 0 || len(JurisdictionRegions("oci", "x")) != 0 {
		t.Error("unexpected region sets")
	}
}
