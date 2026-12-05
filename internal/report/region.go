package report

import (
	"cmp"
	"slices"
)

// MinRegionSavingPct is the smallest saving (percent of the current on-demand price) that gets a "cheaper region" row (S100).
const MinRegionSavingPct = 15.0

// regionGroups is the jurisdiction of each region a cloud sells, from the vendor's own region lists (checked 2026-11-28):
// docs.aws.amazon.com/global-infrastructure/latest/regions/aws-regions.html and learn.microsoft.com/azure/reliability/regions-list.
// "eu" is EU member states only: UK, Switzerland and Norway are not in it. A region not listed here has no jurisdiction, so no suggestion.
// Oracle prices every region the same, so it is not listed.
// GCP (checked 2026-11-29): docs.cloud.google.com/compute/docs/regions-zones; only jurisdictions with two or more regions are listed. europe-west2 (UK) and europe-west6 (Switzerland) are not EU.
var regionGroups = map[string]map[string]string{
	"aws": {
		"eu-central-1": "eu", "eu-west-1": "eu", "eu-west-3": "eu", "eu-south-1": "eu", "eu-south-2": "eu", "eu-north-1": "eu",
		"us-east-1": "us", "us-east-2": "us", "us-west-1": "us", "us-west-2": "us",
		"ca-central-1": "ca", "ca-west-1": "ca",
		"ap-southeast-2": "au", "ap-southeast-4": "au",
		"ap-south-1": "in", "ap-south-2": "in",
		"ap-northeast-1": "jp", "ap-northeast-3": "jp",
	},
	"gcp": {
		"europe-central2": "eu", "europe-north1": "eu", "europe-north2": "eu", "europe-southwest1": "eu", "europe-west1": "eu", "europe-west3": "eu", "europe-west4": "eu", "europe-west8": "eu", "europe-west9": "eu", "europe-west10": "eu", "europe-west12": "eu",
		"us-central1": "us", "us-east1": "us", "us-east4": "us", "us-east5": "us", "us-south1": "us", "us-west1": "us", "us-west2": "us", "us-west3": "us", "us-west4": "us",
		"northamerica-northeast1": "ca", "northamerica-northeast2": "ca",
		"asia-northeast1": "jp", "asia-northeast2": "jp",
		"asia-south1": "in", "asia-south2": "in",
		"australia-southeast1": "au", "australia-southeast2": "au",
	},
	"azure": {
		"westeurope": "eu", "northeurope": "eu", "francecentral": "eu", "germanywestcentral": "eu", "swedencentral": "eu", "italynorth": "eu", "spaincentral": "eu", "polandcentral": "eu",
		"eastus": "us", "eastus2": "us", "centralus": "us", "northcentralus": "us", "southcentralus": "us", "westus": "us", "westus2": "us", "westus3": "us", "westcentralus": "us",
		"uksouth": "uk", "ukwest": "uk",
		"canadacentral": "ca", "canadaeast": "ca",
		"australiaeast": "au", "australiasoutheast": "au",
		"japaneast": "jp", "japanwest": "jp",
		"centralindia": "in", "southindia": "in", "westindia": "in",
		"koreacentral": "kr", "koreasouth": "kr",
	},
}

// SameJurisdiction reports whether two regions of one cloud are in the same known jurisdiction.
func SameJurisdiction(provider, a, b string) bool {
	g := regionGroups[provider]
	return g[a] != "" && g[a] == g[b]
}

// JurisdictionRegions lists the other regions of the same cloud and jurisdiction as region, sorted; none when region is unknown.
func JurisdictionRegions(provider, region string) (out []string) {
	for r := range regionGroups[provider] {
		if r != region && SameJurisdiction(provider, region, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return
}

// regionPriceURL is the vendor's public price page, with no query or referral code.
var regionPriceURL = map[string]string{
	"aws":   "https://aws.amazon.com/ec2/pricing/on-demand/",
	"azure": "https://azure.microsoft.com/pricing/details/virtual-machines/linux/",
	"gcp":   "https://cloud.google.com/compute/vm-instance-pricing",
}

// RegionPrice is one region's USD price per node-hour. Hourly 0 means the type is not sold there (or the lookup failed); Spot 0 means no public spot price.
type RegionPrice struct {
	Region string
	Hourly float64
	Spot   float64
}

// RegionInput is one node type of the cluster: how many on-demand nodes run it, its price where it runs and its price in the other regions of the cloud.
type RegionInput struct {
	Provider, Type string
	Nodes          int
	Current        RegionPrice
	Others         []RegionPrice
}

// RegionMove is a node type that costs less in another region of the same jurisdiction. Monthly is the saving of moving all Nodes.
type RegionMove struct {
	Provider, Type, From, To string
	Nodes                    int
	FromHourly, ToHourly     float64
	FromSpot, ToSpot         float64 `json:",omitempty"` // both present or both 0
	Percent, Monthly         float64
	URL                      string
}

// BuildCheaperRegion picks, per node type, the cheapest other region of the same jurisdiction and keeps it when it is at least
// MinRegionSavingPct cheaper. Biggest saving first. A price of 0 (not sold, failed lookup) is never a target.
func BuildCheaperRegion(in []RegionInput) []RegionMove {
	var out []RegionMove
	for _, x := range in {
		if x.Nodes <= 0 || x.Current.Hourly <= 0 {
			continue
		}
		best := RegionPrice{}
		for _, o := range x.Others {
			if o.Hourly > 0 && SameJurisdiction(x.Provider, x.Current.Region, o.Region) &&
				(best.Hourly == 0 || o.Hourly < best.Hourly || (o.Hourly == best.Hourly && o.Region < best.Region)) {
				best = o
			}
		}
		if best.Hourly == 0 {
			continue
		}
		pct := (x.Current.Hourly - best.Hourly) / x.Current.Hourly * 100
		if pct < MinRegionSavingPct {
			continue
		}
		m := RegionMove{x.Provider, x.Type, x.Current.Region, best.Region, x.Nodes, x.Current.Hourly, best.Hourly, 0, 0, pct,
			(x.Current.Hourly - best.Hourly) * float64(x.Nodes) * HoursPerMonth, regionPriceURL[x.Provider]}
		if x.Current.Spot > 0 && best.Spot > 0 {
			m.FromSpot, m.ToSpot = x.Current.Spot, best.Spot
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b RegionMove) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(a.Type, b.Type))
	})
	return out
}
