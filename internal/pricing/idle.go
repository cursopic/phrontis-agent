package pricing

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// S91: list prices of the idle-resource kinds, from the public AWS price files, checked 2026-11-28:
//   - AmazonEC2 (the file Hourly already loads): standard EBS snapshot storage (Product Family "Storage Snapshot", usageType ...EBS:SnapshotUsage,
//     GB-Mo) and NAT gateway hours (Product Family "NAT Gateway", usageType ...NatGateway-Hours, Hrs);
//   - AmazonVPC: a public IPv4 address that is idle (usageType ...PublicIPv4:IdleAddress, Hrs; the Elastic IP price);
//   - AWSELB: load balancer hours, Application, Network and Classic.
// A kind with no usable row is absent, never guessed.

// Keys of the map AWSIdle returns.
const (
	IdleSnapshotGBMonth = "snapshot-gb-month"
	IdleNATHour         = "nat-hour"
	IdleEIPHour         = "eip-hour"
	IdleALBHour         = "alb-hour"
	IdleNLBHour         = "nlb-hour"
)

// Keys inside awsCache.EBS for rows that are not volumes. "x:" cannot pass typeRe, so EBSMonthly never serves them.
const (
	ebsSnapshotKey = "x:snapshot"
	ebsNATKey      = "x:nat-hours"
)

// idleKey names the EC2 price row of a snapshot or a NAT gateway, or "". The usageType carries a region prefix ("EUC1-"),
// except in us-east-1; "RegionalNatGateway-Hours" and "EBS:SnapshotUsage.outposts" are other products and do not match.
func idleKey(f func(string) string) string {
	u, pf := f("usageType"), f("Product Family")
	switch {
	case pf == "Storage Snapshot" && f("Unit") == "GB-Mo" && usageIs(u, "EBS:SnapshotUsage"):
		return ebsSnapshotKey
	case pf == "NAT Gateway" && f("Unit") == "Hrs" && usageIs(u, "NatGateway-Hours"):
		return ebsNATKey
	}
	return ""
}

func usageIs(u, name string) bool { return u == name || strings.HasSuffix(u, "-"+name) }

// AWSIdle returns the USD prices of the S91 kinds in a region (see the Idle* keys). Sources that fail leave their keys
// out; the error says which, for the caller's log, and the map is never nil.
func (c *Client) AWSIdle(ctx context.Context, region string) (map[string]float64, error) {
	out := map[string]float64{}
	if !regionRe.MatchString(region) {
		return out, fmt.Errorf("refusing odd region %q", region)
	}
	var errs []error
	if d, err := c.awsRegion(ctx, region); err != nil {
		errs = append(errs, err)
	} else {
		if p, ok := d.EBS[ebsSnapshotKey]; ok {
			out[IdleSnapshotGBMonth] = p
		}
		if p, ok := d.EBS[ebsNATKey]; ok {
			out[IdleNATHour] = p
		}
	}
	if m, err := c.ELBHourly(ctx, region); err != nil {
		errs = append(errs, err)
	} else {
		if p, ok := m["alb"]; ok {
			out[IdleALBHour] = p
		}
		if p, ok := m["nlb"]; ok {
			out[IdleNLBHour] = p
		}
	}
	if p, err := c.eipHourly(ctx, region); err != nil {
		errs = append(errs, err)
	} else {
		out[IdleEIPHour] = p
	}
	return out, errors.Join(errs...)
}

// eipHourly reads the AmazonVPC price list (kept in memory for the run).
func (c *Client) eipHourly(ctx context.Context, region string) (float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.eip[region]; ok {
		return p, nil
	}
	base := c.AWSBase
	if base == "" {
		base = "https://pricing.us-east-1.amazonaws.com"
	}
	resp, err := c.get(ctx, base+"/offers/v1.0/aws/AmazonVPC/current/"+region+"/index.csv")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	p, err := parseIdleEIP(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("%w in %s", err, region)
	}
	if c.eip == nil {
		c.eip = map[string]float64{}
	}
	c.eip[region] = p
	return p, nil
}

var eipCols = []string{"TermType", "Unit", "PricePerUnit", "Currency", "Location Type", "usageType"}

// parseIdleEIP returns the on-demand USD per hour of an idle public IPv4 address. No such row, or two that disagree, is an error.
func parseIdleEIP(r io.Reader) (float64, error) {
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
			for _, name := range eipCols {
				if _, ok := col[name]; !ok {
					return 0, fmt.Errorf("aws vpc price list lacks column %q", name)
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
		if f("TermType") != "OnDemand" || f("Location Type") != "AWS Region" || f("Unit") != "Hrs" || f("Currency") != "USD" || !usageIs(f("usageType"), "PublicIPv4:IdleAddress") {
			continue
		}
		p, err := strconv.ParseFloat(f("PricePerUnit"), 64)
		if err != nil || math.IsInf(p, 0) || math.IsNaN(p) || p <= 0 || (found && p != price) {
			return 0, errors.New("unusable Elastic IP price")
		}
		price, found = p, true
	}
	if col == nil {
		return 0, errors.New("aws vpc price list has no SKU header row")
	}
	if !found {
		return 0, errors.New("no Elastic IP price")
	}
	return price, nil
}
