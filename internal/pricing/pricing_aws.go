package pricing

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// awsCache is one region's price list as cached on disk: hourly USD by instance type, and EBS USD per GB-month by volume type.
type awsCache struct {
	FetchedAt time.Time
	Prices    map[string]float64
	EBS       map[string]float64
	Specs     map[string]spec
}

// spec is what the price list says an instance type is made of.
type spec struct {
	VCPU   int
	MemGiB float64
	Arm    bool
}

// Type is a current-generation, non-GPU EC2 instance type with its on-demand Linux price.
type Type struct {
	VCPU   int
	MemGiB float64
	Arm    bool
	Hourly float64
}

// EC2Types returns every instance type of a region that has both a price and a spec. It shares the region's single download.
func (c *Client) EC2Types(ctx context.Context, region string) (map[string]Type, error) {
	if !regionRe.MatchString(region) {
		return nil, fmt.Errorf("refusing odd region %q", region)
	}
	d, err := c.awsRegion(ctx, region)
	if err != nil {
		return nil, err
	}
	out := map[string]Type{}
	for t, sp := range d.Specs {
		if p, ok := d.Prices[t]; ok {
			out[t] = Type{sp.VCPU, sp.MemGiB, sp.Arm, p}
		}
	}
	return out, nil
}

// EBSMonthly returns the on-demand USD price of one GB-month of an EBS volume type (gp3, io2, ...) in a region.
// It shares the region's single download with Hourly.
func (c *Client) EBSMonthly(ctx context.Context, region, volType string) (float64, error) {
	if !regionRe.MatchString(region) || !typeRe.MatchString(volType) {
		return 0, fmt.Errorf("refusing odd region %q or volume type %q", region, volType)
	}
	d, err := c.awsRegion(ctx, region)
	if err != nil {
		return 0, err
	}
	p, ok := d.EBS[volType]
	if !ok {
		return 0, fmt.Errorf("no EBS price for %s in %s", volType, region)
	}
	return p, nil
}

func (c *Client) awsRegion(ctx context.Context, region string) (awsCache, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, ok := c.aws[region]; ok {
		return d, nil
	}
	var file string
	if c.CacheDir != "" {
		file = filepath.Join(c.CacheDir, "aws-ec2-"+region+".json")
		if b, err := os.ReadFile(file); err == nil {
			var ac awsCache
			// A cache without EBS rows or specs predates storage pricing or node simulation: treat it as stale so it refetches.
			if json.Unmarshal(b, &ac) == nil && len(ac.Prices) > 0 && len(ac.EBS) > 0 && ac.EBS[ebsNATKey] > 0 && len(ac.Specs) > 0 && !ac.FetchedAt.After(c.now()) && c.now().Sub(ac.FetchedAt) < cacheTTL {
				return c.remember(region, ac), nil
			}
		}
	}
	base := c.AWSBase
	if base == "" {
		base = "https://pricing.us-east-1.amazonaws.com"
	}
	resp, err := c.get(ctx, base+"/offers/v1.0/aws/AmazonEC2/current/"+region+"/index.csv")
	if err != nil {
		return awsCache{}, err
	}
	defer resp.Body.Close()
	prices, ebs, specs, err := parseAWS(resp.Body)
	if err != nil {
		return awsCache{}, err
	}
	d := awsCache{c.now(), prices, ebs, specs}
	if file != "" { // a cache that cannot be written only costs the next run a download
		if b, err := json.Marshal(d); err == nil && os.MkdirAll(c.CacheDir, 0o755) == nil {
			writeAtomic(file, b)
		}
	}
	return c.remember(region, d), nil
}

// writeAtomic renames a finished temp file into place, so another process never reads a truncated cache. Errors only cost a download.
func writeAtomic(file string, b []byte) {
	f, err := os.CreateTemp(filepath.Dir(file), ".tmp-*")
	if err != nil {
		return
	}
	_, werr := f.Write(b)
	if cerr := f.Close(); werr != nil || cerr != nil || os.Rename(f.Name(), file) != nil {
		os.Remove(f.Name())
	}
}

func (c *Client) remember(region string, d awsCache) awsCache {
	if c.aws == nil {
		c.aws = map[string]awsCache{}
	}
	c.aws[region] = d
	return d
}

var awsCols = []string{"TermType", "Operating System", "Tenancy", "Pre Installed S/W", "CapacityStatus", "Unit", "Currency", "PricePerUnit", "Instance Type", "Product Family", "Volume API Name", "Location Type", "Current Generation", "vCPU", "Memory", "Physical Processor", "GPU"}

// parseAWS streams an EC2 price list CSV and returns on-demand Linux hourly USD by instance type,
// and on-demand EBS USD per GB-month by volume type (gp3, io2, ...), in one pass.
// shortcut: EBS provisioned IOPS and throughput rows (gp3/io1/io2) are not priced, only the per-GB storage rate; add them when volumes with extra IOPS matter.
func parseAWS(r io.Reader) (map[string]float64, map[string]float64, map[string]spec, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	var col map[string]int
	out, ebs, specs := map[string]float64{}, map[string]float64{}, map[string]spec{}
	for {
		row, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, nil, err
		}
		if col == nil {
			if len(row) == 0 || row[0] != "SKU" {
				continue // the file opens with metadata rows
			}
			col = map[string]int{}
			for i, name := range row {
				col[name] = i
			}
			for _, name := range awsCols {
				if _, ok := col[name]; !ok {
					return nil, nil, nil, fmt.Errorf("aws price list lacks column %q", name)
				}
			}
			continue
		}
		f := func(name string) string {
			if i := col[name]; i < len(row) {
				return row[i]
			}
			return ""
		}
		if idle := idleKey(f); f("Product Family") == "Storage" || idle != "" { // idle: S91 snapshot and NAT rows, kept beside the volume prices
			// "Location Type" excludes Local Zones and Wavelength; io2 says "GB-month", the rest "GB-Mo".
			v := f("Volume API Name")
			if idle != "" {
				v = idle
			}
			if f("TermType") == "OnDemand" && f("Location Type") == "AWS Region" && v != "" &&
				(f("Unit") == "GB-Mo" || f("Unit") == "GB-month" || idle != "") && f("Currency") == "USD" {
				// An unreadable or conflicting storage price leaves that volume type unpriced (-1, dropped below),
				// never guessed, and never fails the instance prices that share this file.
				p, err := strconv.ParseFloat(f("PricePerUnit"), 64)
				if old, ok := ebs[v]; err != nil || (ok && old != p) {
					ebs[v] = -1
				} else if p > 0 {
					ebs[v] = p
				}
			}
			continue
		}
		if f("TermType") != "OnDemand" || f("Operating System") != "Linux" || f("Tenancy") != "Shared" || f("Pre Installed S/W") != "NA" ||
			f("CapacityStatus") != "Used" || f("Unit") != "Hrs" || f("Currency") != "USD" {
			continue
		}
		p, err := strconv.ParseFloat(f("PricePerUnit"), 64)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("aws price %q: %w", f("PricePerUnit"), err)
		}
		if p <= 0 {
			continue
		}
		t := f("Instance Type")
		if old, ok := out[t]; ok && old != p {
			return nil, nil, nil, fmt.Errorf("aws price list has two prices for %s: %v and %v", t, old, p)
		}
		out[t] = p
		if sp, ok := parseSpec(f); ok {
			specs[t] = sp
		}
	}
	if col == nil {
		return nil, nil, nil, errors.New("aws price list has no SKU header row")
	}
	for v, p := range ebs {
		if p < 0 {
			delete(ebs, v)
		}
	}
	return out, ebs, specs, nil
}

// parseSpec reads vCPU and memory ("8 GiB"; "NA" for some types) of a kept row; GPU and previous-generation types are not candidates.
func parseSpec(f func(string) string) (spec, bool) {
	if f("Current Generation") != "Yes" || f("GPU") != "" {
		return spec{}, false
	}
	v, err := strconv.Atoi(f("vCPU"))
	m, ok := strings.CutSuffix(f("Memory"), " GiB")
	g, err2 := strconv.ParseFloat(strings.ReplaceAll(m, ",", ""), 64)
	if err != nil || !ok || err2 != nil || v <= 0 || g <= 0 {
		return spec{}, false
	}
	return spec{v, g, strings.Contains(f("Physical Processor"), "Graviton")}, true
}
