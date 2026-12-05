package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Region comparison (S100) needs the price of one node type in several regions of a cloud.
// AWS: the bulk EC2 file is 180-280 MB per region, too heavy to load for every region of a jurisdiction. The page
// aws.amazon.com/ec2/pricing/on-demand reads a per-region Linux on-demand JSON of 0.3-0.4 MB (about 30 KB compressed) from
// b0.p.awsstatic.com; it is the vendor's own public price data, with no key. Checked 2026-11-28: same price as the bulk file
// for g5.12xlarge in eu-north-1, and one price per type. The URL is not a documented API, so a failed or changed response skips the region.
// Azure: the Retail Prices API the node prices already use.
// Both are cached for cacheTTL, so a region is fetched at most once a day.

// ErrNotSold means the cloud has no on-demand price for the type in that region.
var ErrNotSold = errors.New("not sold in this region")

// awsFeedLocation is the feed's name of each AWS region that report.regionGroups lists (checked 2026-11-28, all answer).
var awsFeedLocation = map[string]string{
	"eu-central-1": "EU (Frankfurt)", "eu-west-1": "EU (Ireland)", "eu-west-3": "EU (Paris)", "eu-south-1": "EU (Milan)", "eu-south-2": "EU (Spain)", "eu-north-1": "EU (Stockholm)",
	"us-east-1": "US East (N. Virginia)", "us-east-2": "US East (Ohio)", "us-west-1": "US West (N. California)", "us-west-2": "US West (Oregon)",
	"ca-central-1": "Canada (Central)", "ca-west-1": "Canada West (Calgary)",
	"ap-southeast-2": "Asia Pacific (Sydney)", "ap-southeast-4": "Asia Pacific (Melbourne)",
	"ap-south-1": "Asia Pacific (Mumbai)", "ap-south-2": "Asia Pacific (Hyderabad)",
	"ap-northeast-1": "Asia Pacific (Tokyo)", "ap-northeast-3": "Asia Pacific (Osaka)",
}

// regionFetchTimeout bounds one region's download, so a slow vendor cannot eat the report's time.
const regionFetchTimeout = 15 * time.Second

type regionCache struct {
	FetchedAt time.Time
	Prices    map[string]float64
}

// RegionHourly is the list price per hour in USD of k's type in k's region, for comparing regions. Spot is the Azure spot price
// when k.Spot; AWS has no public spot list, so a spot key on AWS is an error. Unknown AWS regions and types not sold give ErrNotSold or an error, never a guess.
func (c *Client) RegionHourly(ctx context.Context, k Key) (float64, error) {
	if !regionRe.MatchString(k.Region) || !typeRe.MatchString(k.Type) {
		return 0, fmt.Errorf("refusing odd region %q or type %q", k.Region, k.Type)
	}
	switch k.Provider {
	case "aws":
		if k.Spot {
			return 0, errors.New("aws has no public spot price list")
		}
		prices, err := c.awsFeed(ctx, k.Region)
		if err != nil {
			return 0, err
		}
		if p, ok := prices[k.Type]; ok {
			return p, nil
		}
		return 0, ErrNotSold
	case "azure":
		return c.azureRegion(ctx, k)
	case "gcp":
		p, _, err := c.gcpHourly(ctx, k)
		if err != nil && strings.Contains(err.Error(), "in the catalog") {
			err = ErrNotSold // the catalog has no such price for that region: not an error to warn about
		}
		return p, err
	}
	return 0, fmt.Errorf("no region prices for %q", k.Provider)
}

func (c *Client) awsFeed(ctx context.Context, region string) (map[string]float64, error) {
	loc, ok := awsFeedLocation[region]
	if !ok {
		return nil, fmt.Errorf("no price feed name for %s", region)
	}
	c.regMu.Lock()
	defer c.regMu.Unlock() // held across the download, like mu: a cold region downloads once
	if d, ok := c.reg[region]; ok && c.now().Sub(d.FetchedAt) < cacheTTL {
		return d.Prices, nil
	}
	var file string
	if c.CacheDir != "" {
		file = filepath.Join(c.CacheDir, "aws-feed-"+region+".json")
		if b, err := os.ReadFile(file); err == nil {
			var d regionCache
			if json.Unmarshal(b, &d) == nil && len(d.Prices) > 0 && !d.FetchedAt.After(c.now()) && c.now().Sub(d.FetchedAt) < cacheTTL {
				return c.rememberFeed(region, d), nil
			}
		}
	}
	base := c.AWSFeedBase
	if base == "" {
		base = "https://b0.p.awsstatic.com"
	}
	ctx, cancel := context.WithTimeout(ctx, regionFetchTimeout)
	defer cancel()
	resp, err := c.get(ctx, base+"/pricing/2.0/meteredUnitMaps/ec2/USD/current/ec2-ondemand-without-sec-sel/"+url.PathEscape(loc)+"/Linux/index.json")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	prices, err := parseAWSFeed(io.LimitReader(resp.Body, 16<<20), loc) // net/http undoes the feed's gzip
	if err != nil {
		return nil, fmt.Errorf("aws price feed for %s: %w", region, err)
	}
	d := regionCache{c.now(), prices}
	if file != "" { // a cache that cannot be written only costs the next run a download
		if b, err := json.Marshal(d); err == nil && os.MkdirAll(c.CacheDir, 0o755) == nil {
			writeAtomic(file, b)
		}
	}
	return c.rememberFeed(region, d), nil
}

func (c *Client) rememberFeed(region string, d regionCache) map[string]float64 {
	if c.reg == nil {
		c.reg = map[string]regionCache{}
	}
	c.reg[region] = d
	return d.Prices
}

// parseAWSFeed reads the feed's Linux on-demand rows of one location: price by instance type. Two prices for a type, or an
// unreadable one, leave that type unpriced; an empty result is an error.
func parseAWSFeed(r io.Reader, location string) (map[string]float64, error) {
	// the feed's field names contain spaces, so decode the rows as maps
	var raw struct {
		Manifest struct{ Source, CurrencyCode string } `json:"manifest"`
		Regions  map[string]map[string]map[string]any  `json:"regions"`
	}
	if err := json.NewDecoder(r).Decode(&raw); err != nil {
		return nil, err
	}
	// The feed rows carry no unit or tenancy, so the manifest is what says these are on-demand shared-tenancy USD prices per hour: another source is not read.
	if raw.Manifest.Source != "ec2-ondemand-without-sec-sel" || raw.Manifest.CurrencyCode != "USD" {
		return nil, fmt.Errorf("unexpected feed %q in %q", raw.Manifest.Source, raw.Manifest.CurrencyCode)
	}
	out, bad := map[string]float64{}, map[string]bool{}
	for _, row := range raw.Regions[location] {
		s := func(k string) string { v, _ := row[k].(string); return v }
		if s("Operating System") != "Linux" || s("Pre Installed S/W") != "NA" || s("License Model") != "No License required" || s("Instance Type") == "" {
			continue
		}
		if u, ok := row["Unit"].(string); ok && u != "Hrs" { // fields the feed may add: when present they must say hourly, shared
			continue
		}
		if tn, ok := row["Tenancy"].(string); ok && tn != "Shared" {
			continue
		}
		t := s("Instance Type")
		p, err := strconv.ParseFloat(s("price"), 64)
		if old, ok := out[t]; err != nil || p <= 0 || bad[t] || (ok && old != p) {
			bad[t] = true
			continue
		}
		out[t] = p
	}
	for t := range bad {
		delete(out, t)
	}
	if len(out) == 0 {
		return nil, errors.New("no Linux on-demand prices")
	}
	return out, nil
}

type azureRegionCache struct {
	p   float64
	err error
	at  time.Time
}

// azureRegionRetry is how long a failed lookup is reused, so a dead network costs one call per type and region, not one per report.
const azureRegionRetry = 10 * time.Minute

func (c *Client) azureRegion(ctx context.Context, k Key) (float64, error) {
	c.regMu.Lock()
	defer c.regMu.Unlock()
	if d, ok := c.az[k]; ok && c.now().Sub(d.at) < map[bool]time.Duration{true: cacheTTL, false: azureRegionRetry}[d.err == nil] {
		return d.p, d.err
	}
	ctx, cancel := context.WithTimeout(ctx, regionFetchTimeout)
	defer cancel()
	p, _, err := c.azure(ctx, k)
	if err != nil && strings.HasPrefix(err.Error(), "no azure price for") {
		err = ErrNotSold
	}
	if c.az == nil {
		c.az = map[Key]azureRegionCache{}
	}
	c.az[k] = azureRegionCache{p, err, c.now()}
	return p, err
}
