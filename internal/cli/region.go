package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

// maxRegionLookups caps the vendor calls of one run: a type count times a region count has no other bound, and Azure costs one request each.
const maxRegionLookups = 40

// regionAgree is how far the region feed may differ from the price the report already uses (the documented bulk file or the Azure API).
const regionAgree = 0.01

// regionPricer is what pricing.Client adds for the region comparison; other pricers (tests, none) give no cheaper-region rows.
type regionPricer interface {
	RegionHourly(ctx context.Context, k pricing.Key) (float64, error)
}

// buildCheaperRegion compares each on-demand node type of the cluster with the same type in the other regions of its cloud
// and jurisdiction (report.BuildCheaperRegion keeps the rows that save enough). Spot nodes are left out: their price is not
// the on-demand one compared here. Org discounts are not applied, both sides are list prices. A region that fails to price is
// skipped with one warning, a type the region does not sell is silently absent, and nothing is guessed. pr may be nil.
func buildCheaperRegion(ctx context.Context, pr pricer, keys map[string]pricing.Key, warn io.Writer) []report.RegionMove {
	if a, ok := pr.(*adjusted); ok {
		pr = a.pricer
	}
	rp, ok := pr.(regionPricer)
	if !ok {
		return nil
	}
	nodes := map[pricing.Key]int{}
	for _, k := range keys {
		if !k.Spot {
			nodes[k]++
		}
	}
	warned, lookups := map[string]bool{}, 0
	look := func(k pricing.Key) (float64, error) {
		if lookups++; lookups > maxRegionLookups {
			if !warned["cap"] {
				warned["cap"] = true
				fmt.Fprintf(warn, "phrontis: cheaper-region check stopped after %d price lookups; some regions were not compared\n", maxRegionLookups)
			}
			return 0, pricing.ErrNotSold
		}
		return rp.RegionHourly(ctx, k)
	}
	price := func(k pricing.Key) float64 {
		h, err := look(k)
		if err != nil && !errors.Is(err, pricing.ErrNotSold) && !warned[k.Region] {
			warned[k.Region] = true
			fmt.Fprintf(warn, "phrontis: no %s price for %s in %s: %v; skipping that region in the cheaper-region check\n", k.Provider, k.Type, k.Region, err)
		}
		return h
	}
	// Azure has a public spot price per region; AWS has none.
	spot := func(k pricing.Key) float64 {
		if k.Provider != "azure" {
			return 0
		}
		k.Spot = true
		h, _ := look(k)
		return h
	}
	var in []report.RegionInput
	for _, k := range slices.SortedFunc(maps.Keys(nodes), func(a, b pricing.Key) int {
		return slices.Compare([]string{a.Provider, a.Region, a.Type}, []string{b.Provider, b.Region, b.Type})
	}) {
		others := report.JurisdictionRegions(k.Provider, k.Region)
		if len(others) == 0 {
			continue
		}
		x := report.RegionInput{Provider: k.Provider, Type: pricing.BaseType(k.Type), Nodes: nodes[k], Current: report.RegionPrice{Region: k.Region, Hourly: price(k), Spot: spot(k)}}
		if x.Current.Hourly <= 0 {
			continue
		}
		// Cross-check: the feed must agree with the price the report already uses, or its numbers are not trusted for this type.
		if base, _, err := pr.Hourly(ctx, k); err != nil || base <= 0 || math.Abs(x.Current.Hourly-base)/base > regionAgree {
			fmt.Fprintf(warn, "phrontis: region prices for %s %s in %s do not match the price list the report uses (%v vs %v, %v); no cheaper-region row for it\n", k.Provider, k.Type, k.Region, x.Current.Hourly, base, err)
			continue
		}
		for _, r := range others {
			o := k
			o.Region = r
			x.Others = append(x.Others, report.RegionPrice{Region: r, Hourly: price(o), Spot: spot(o)})
		}
		in = append(in, x)
	}
	return report.BuildCheaperRegion(in)
}
