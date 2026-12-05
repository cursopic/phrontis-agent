package pricing

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// ELBHourly returns the on-demand USD per load-balancer-hour in a region, by kind: "classic", "nlb" and "alb" (S91).
// A kind with no usable row is absent. Source: the AWSELB price list, whose Unit "Hrs" rows are the hourly charge.
// shortcut: only the hourly charge; LCU, data-processed and NLB capacity-unit charges are usage-based, invisible to a read-only agent.
// The file is ~6 KB, so it is kept in memory for the run and has no disk cache.
func (c *Client) ELBHourly(ctx context.Context, region string) (map[string]float64, error) {
	if !regionRe.MatchString(region) {
		return nil, fmt.Errorf("refusing odd region %q", region)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.elb[region]; ok {
		return m, nil
	}
	base := c.AWSBase
	if base == "" {
		base = "https://pricing.us-east-1.amazonaws.com"
	}
	resp, err := c.get(ctx, base+"/offers/v1.0/aws/AWSELB/current/"+region+"/index.csv")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	m, err := parseELB(resp.Body)
	if err != nil {
		return nil, err
	}
	if c.elb == nil {
		c.elb = map[string]map[string]float64{}
	}
	c.elb[region] = m
	return m, nil
}

var elbCols = []string{"TermType", "Unit", "PricePerUnit", "Currency", "Location Type", "operation", "usageType"}

// albUsage is the plain Application LB hour: "TS-" (trust store) and "Outposts-" rows carry other prices.
var albUsage = regexp.MustCompile(`^([A-Z0-9]+-)?LoadBalancerUsage$`)

// parseELB reads an AWSELB price list CSV. Matching on "operation" (not usageType, which has a region prefix except in
// us-east-1): "LoadBalancing" is Classic, "LoadBalancing:Network" is NLB. A bad or conflicting row leaves that kind unpriced.
func parseELB(r io.Reader) (map[string]float64, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	var col map[string]int
	out := map[string]float64{}
	for {
		row, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if col == nil {
			if len(row) == 0 || row[0] != "SKU" {
				continue
			}
			col = map[string]int{}
			for i, name := range row {
				col[name] = i
			}
			for _, name := range elbCols {
				if _, ok := col[name]; !ok {
					return nil, fmt.Errorf("aws elb price list lacks column %q", name)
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
		kind := map[string]string{"LoadBalancing": "classic", "LoadBalancing:Network": "nlb", "LoadBalancing:Application": "alb"}[f("operation")]
		if kind == "alb" && !albUsage.MatchString(f("usageType")) {
			continue
		}
		if kind == "" || f("TermType") != "OnDemand" || f("Location Type") != "AWS Region" || f("Unit") != "Hrs" || f("Currency") != "USD" {
			continue
		}
		p, err := strconv.ParseFloat(f("PricePerUnit"), 64)
		if old, ok := out[kind]; err != nil || math.IsInf(p, 0) || math.IsNaN(p) || (ok && old != p) {
			out[kind] = -1
		} else if p > 0 {
			out[kind] = p
		}
	}
	if col == nil {
		return nil, errors.New("aws elb price list has no SKU header row")
	}
	for k, p := range out {
		if p < 0 {
			delete(out, k)
		}
	}
	return out, nil
}

// DataTransferOut returns the USD per GB of the first tier (first 10 TB a month) of data transfer out of a region to the
// internet, from the AWSDataTransfer price list. Kept in memory for the run; the file is ~0.5 MB, so there is no disk cache.
// shortcut: first tier only, and the account-wide 100 GB free allowance is ignored; both make the estimate higher, never lower.
func (c *Client) DataTransferOut(ctx context.Context, region string) (float64, error) {
	if !regionRe.MatchString(region) {
		return 0, fmt.Errorf("refusing odd region %q", region)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.dto[region]; ok {
		return p, nil
	}
	base := c.AWSBase
	if base == "" {
		base = "https://pricing.us-east-1.amazonaws.com"
	}
	resp, err := c.get(ctx, base+"/offers/v1.0/aws/AWSDataTransfer/current/"+region+"/index.csv")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	p, err := parseDataTransferOut(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("%w in %s", err, region)
	}
	if c.dto == nil {
		c.dto = map[string]float64{}
	}
	c.dto[region] = p
	return p, nil
}

var dtoCols = []string{"TermType", "Unit", "PricePerUnit", "Currency", "StartingRange", "Transfer Type", "To Location", "usageType"}

// parseDataTransferOut reads an AWSDataTransfer price list CSV and returns the on-demand USD per GB of the row that starts at
// 0 GB, goes "AWS Outbound" to "External" (the internet) and belongs to the region (the "Global-" row is the free allowance).
// No such row, or two rows that disagree, is an error: the price is never guessed.
func parseDataTransferOut(r io.Reader) (float64, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	var col map[string]int
	price, found := 0.0, false
	for {
		row, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		if col == nil {
			if len(row) == 0 || row[0] != "SKU" {
				continue
			}
			col = map[string]int{}
			for i, name := range row {
				col[name] = i
			}
			for _, name := range dtoCols {
				if _, ok := col[name]; !ok {
					return 0, fmt.Errorf("aws data transfer price list lacks column %q", name)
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
		if f("TermType") != "OnDemand" || f("Transfer Type") != "AWS Outbound" || f("To Location") != "External" || f("StartingRange") != "0" ||
			f("Unit") != "GB" || f("Currency") != "USD" || strings.HasPrefix(f("usageType"), "Global-") || !strings.HasSuffix(f("usageType"), "DataTransfer-Out-Bytes") {
			continue
		}
		p, err := strconv.ParseFloat(f("PricePerUnit"), 64)
		if err != nil || math.IsInf(p, 0) || math.IsNaN(p) || p <= 0 || (found && p != price) {
			return 0, errors.New("unusable data transfer price")
		}
		price, found = p, true
	}
	if col == nil {
		return 0, errors.New("aws data transfer price list has no SKU header row")
	}
	if !found {
		return 0, errors.New("no data transfer out price")
	}
	return price, nil
}
