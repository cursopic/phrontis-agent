package cli

import (
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/cursopic/phrontis/internal/nodepolicy"
	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

// NodePrice is what one node costs per hour in total and where that figure came from ("flat" for the fallback).
type NodePrice struct {
	Node, Source string
	Hourly       float64
}

type pricer interface {
	Hourly(ctx context.Context, k pricing.Key) (float64, string, error)
	EBSMonthly(ctx context.Context, region, volType string) (float64, error)
	ELBHourly(ctx context.Context, region string) (map[string]float64, error)
	DataTransferOut(ctx context.Context, region string) (float64, error)
	EC2Types(ctx context.Context, region string) (map[string]pricing.Type, error)
}

// karpenterCategories is Karpenter's documented c/m/r instance categories: drops burstable (t), GPU, storage and metal-only families.
var karpenterCategories = regexp.MustCompile(`^[cmr][0-9]`)

// nodeOffers lists the instance types a Karpenter pool could use, priced at on-demand list price. Like lbPrices, it needs
// exactly one AWS region among the priced nodes; otherwise (or on a lookup error) there are no offers. pr may be nil.
// shortcut: Graviton left out — images must be multi-arch; add when the agent reports node arch.
func nodeOffers(ctx context.Context, pr pricer, keys map[string]pricing.Key, warn io.Writer) []report.Offer {
	regions := map[string]bool{}
	for _, k := range keys {
		if k.Provider == "aws" {
			regions[k.Region] = true
		}
	}
	if pr == nil || len(regions) != 1 {
		return nil
	}
	region := slices.Collect(maps.Keys(regions))[0]
	types, err := pr.EC2Types(ctx, region)
	if err != nil {
		fmt.Fprintf(warn, "phrontis: no instance types in %s: %v; skipping the Karpenter section\n", region, err)
		return nil
	}
	var out []report.Offer
	for _, name := range slices.Sorted(maps.Keys(types)) {
		t, fam := types[name], strings.SplitN(name, ".", 2)[0]
		if t.Arm || !karpenterCategories.MatchString(fam) || strings.Contains(name, ".metal") { // also m7i.metal-24xl
			continue
		}
		out = append(out, report.Offer{Type: name, Family: fam, Hourly: t.Hourly,
			Capacity: report.Resources{MilliCPU: int64(t.VCPU) * 1000, MemBytes: int64(t.MemGiB * (1 << 30))}})
	}
	return out
}

// nodePoolYAML is the NodePool for a simulation: the cheapest families, amd64, spot allowed only if some pods are spot-safe.
// Phrontis does not know the cluster's EC2NodeClass, so the user points nodeClassRef at theirs.
func nodePoolYAML(n report.NodePool) (string, error) {
	y, err := nodepolicy.NodePool(nodepolicy.Policy{Name: "phrontis", NodeClass: "default", Families: n.Families,
		Arch: []string{"amd64"}, Spot: n.SpotShare > 0})
	return "# Set nodeClassRef.name to your EC2NodeClass before you apply.\n" + string(y), err
}

// renderKarpenter prints the KARPENTER section; nothing when there is no simulation.
func renderKarpenter(out io.Writer, k *karpenter) {
	if k == nil {
		return
	}
	fmt.Fprintf(out, "\nKARPENTER (simulated from the requests above with the rightsizing applied; nothing is applied to your cluster)\n")
	fmt.Fprintf(out, "%.2f/month now → %.2f/month simulated: %d × %s, %.0f%% of it on spot-safe nodes\n", k.Current, k.Monthly, k.Nodes, k.Type, 100*k.SpotShare)
	fmt.Fprintln(out, "on-demand list prices; spot savings are in the SPOT section")
	if k.Unplaced > 0 {
		fmt.Fprintf(out, "%d pod(s) fit no instance type and are left out of the simulation\n", k.Unplaced)
	}
	if k.GPUPods > 0 {
		fmt.Fprintf(out, "%d GPU pod(s) left out: their nodes stay as they are and are not in the figures above\n", k.GPUPods)
	}
	if len(k.OnDemand) > 0 {
		fmt.Fprintf(out, "keep on-demand (single replica or not a Deployment; nodeSelector karpenter.sh/capacity-type: on-demand): %s\n", strings.Join(k.OnDemand, ", "))
	}
	fmt.Fprintf(out, "\n%s", k.YAML)
}

// ebsPrices looks up USD per GiB-month for each EBS type in vols. The region is the one AWS region of the priced nodes;
// with none or several, EBS volumes stay unpriced (a PV does not say which region it lives in). pr may be nil.
// AWS quotes per "GB" but bills the provisioned GiB, so the per-GB rate is applied to GiB.
func ebsPrices(ctx context.Context, pr pricer, vols []report.Volume, keys map[string]pricing.Key, warn io.Writer) map[string]float64 {
	regions := map[string]bool{}
	for _, k := range keys {
		if k.Provider == "aws" {
			regions[k.Region] = true
		}
	}
	out := map[string]float64{}
	if pr == nil || len(regions) != 1 {
		return out
	}
	region := slices.Collect(maps.Keys(regions))[0]
	var types []string
	for _, v := range vols {
		types = append(types, v.Type)
		if v.Type == "gp2" {
			types = append(types, "gp3") // the target price of the gp2 -> gp3 change, even with no gp3 volume
		}
	}
	for _, t := range types {
		if _, done := out[t]; t == "" || done {
			continue
		}
		p, err := pr.EBSMonthly(ctx, region, t)
		if err != nil {
			fmt.Fprintf(warn, "phrontis: no EBS price for %s in %s: %v; leaving those volumes unpriced\n", t, region, err)
			p = -1
		}
		out[t] = p
	}
	for t, p := range out {
		if p < 0 {
			delete(out, t) // after the loop, so each failing type warns once
		}
	}
	return out
}

// lbPrices looks up USD per load-balancer-hour by kind. Like ebsPrices, it needs exactly one AWS region among the priced
// nodes; otherwise (or on a lookup error) every load balancer stays unpriced. pr may be nil.
func lbPrices(ctx context.Context, pr pricer, lbs []report.LoadBalancer, keys map[string]pricing.Key, warn io.Writer) map[string]float64 {
	regions := map[string]bool{}
	for _, k := range keys {
		if k.Provider == "aws" {
			regions[k.Region] = true
		}
	}
	if pr == nil || len(lbs) == 0 || len(regions) != 1 {
		return nil
	}
	region := slices.Collect(maps.Keys(regions))[0]
	m, err := pr.ELBHourly(ctx, region)
	if err != nil {
		fmt.Fprintf(warn, "phrontis: no load balancer price in %s: %v; leaving load balancers unpriced\n", region, err)
		return nil
	}
	return m
}

// priceNodes sets nodes[i].Prices from pr for every node that has a key, looking each distinct key up once.
// A failed lookup warns once and leaves those nodes on the flat prices. pr may be nil (--cloud-prices=false).
func priceNodes(ctx context.Context, pr pricer, nodes []report.Node, keys map[string]pricing.Key, flat report.Prices, warn io.Writer) []NodePrice {
	type res struct {
		hourly float64
		source string
		err    error
	}
	seen := map[pricing.Key]res{}
	out := make([]NodePrice, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		out[i] = NodePrice{n.Name, "flat", flat.Monthly(n.Capacity) / report.HoursPerMonth}
		k, ok := keys[n.Name]
		if !ok || pr == nil {
			continue
		}
		r, done := seen[k]
		if !done {
			r.hourly, r.source, r.err = pr.Hourly(ctx, k)
			if r.err == nil && report.Split(r.hourly, n.Capacity, flat) == (report.Prices{}) {
				r.err = fmt.Errorf("unusable price %v", r.hourly)
			}
			if r.err != nil {
				fmt.Fprintf(warn, "phrontis: no cloud price for %s %s in %s: %v; using flat prices\n", k.Provider, pricing.BaseType(k.Type), k.Region, r.err)
			}
			seen[k] = r
		}
		if r.err == nil {
			n.Prices = report.Split(r.hourly, n.Capacity, flat)
			out[i] = NodePrice{n.Name, r.source, r.hourly}
		}
	}
	return out
}
