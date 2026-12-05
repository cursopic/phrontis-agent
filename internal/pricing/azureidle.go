package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
)

// Spec 048: retail prices of the Azure idle kinds, from the Azure Retail Prices API (the one that already prices nodes),
// https://learn.microsoft.com/en-us/rest/api/cost-management/retail-prices/azure-retail-prices, checked 2026-11-28:
//   - managed disks: serviceName 'Storage', productName 'Premium SSD Managed Disks', 'Standard SSD Managed Disks' or 'Standard HDD Managed Disks';
//     the monthly price of a tier is the meter "<tier> <LRS|ZRS> Disk", unit "1/Month" (for example "P10 LRS Disk", "E10 LRS Disk", "S10 LRS Disk");
//   - public IP addresses: serviceName 'Virtual Network', productName 'IP Addresses'; the hourly price is the meter "<Basic|Standard> IPv4 Static Public IP".
// A kind with no usable row is absent, never guessed.

// Keys of the map AzureIdle returns: "disk:<meter>" is USD per month, "ip:<meter>" USD per hour.
const (
	azureDiskPrefix = "disk:"
	azureIPPrefix   = "ip:"
)

// azureDiskTiers are the disk sizes (GiB) of each tier number: a disk is billed as the smallest tier that holds it.
var azureDiskTiers = []struct{ GiB, Tier int }{
	{4, 1}, {8, 2}, {16, 3}, {32, 4}, {64, 6}, {128, 10}, {256, 15}, {512, 20}, {1024, 30}, {2048, 40}, {4096, 50}, {8192, 60}, {16384, 70}, {32767, 80},
}

// AzureDiskKey is the AzureIdle key of a disk of this type and size ("" when the type is not priced here: Ultra and Premium SSD v2 bill by size and speed).
func AzureDiskKey(sku string, gib int) string {
	letter, redundancy := "", ""
	switch {
	case strings.HasPrefix(sku, "Premium_"):
		letter = "P"
	case strings.HasPrefix(sku, "StandardSSD_"):
		letter = "E"
	case strings.HasPrefix(sku, "Standard_"):
		letter = "S"
	}
	switch {
	case strings.HasSuffix(sku, "_LRS"):
		redundancy = "LRS"
	case strings.HasSuffix(sku, "_ZRS"):
		redundancy = "ZRS"
	}
	if letter == "" || redundancy == "" || gib <= 0 {
		return ""
	}
	for _, t := range azureDiskTiers {
		if gib <= t.GiB {
			return fmt.Sprintf("%s%s%d %s Disk", azureDiskPrefix, letter, t.Tier, redundancy)
		}
	}
	return ""
}

// AzureIPKey is the AzureIdle key of an idle static IPv4 address of this tier ("" for any other).
func AzureIPKey(sku string) string {
	if sku != "Basic" && sku != "Standard" {
		return ""
	}
	return azureIPPrefix + sku + " IPv4 Static Public IP"
}

type azureIdleQuery struct{ product, service, prefix, unit string }

var azureIdleQueries = []azureIdleQuery{
	{"Premium SSD Managed Disks", "Storage", azureDiskPrefix, "1/Month"},
	{"Standard SSD Managed Disks", "Storage", azureDiskPrefix, "1/Month"},
	{"Standard HDD Managed Disks", "Storage", azureDiskPrefix, "1/Month"},
	{"IP Addresses", "Virtual Network", azureIPPrefix, "1 Hour"},
}

// AzureIdle returns the retail USD prices for a region (see the keys above). A query that fails leaves its keys out; the error says which,
// for the caller's log, and the map is never nil.
func (c *Client) AzureIdle(ctx context.Context, region string) (map[string]float64, error) {
	out := map[string]float64{}
	if !regionRe.MatchString(region) {
		return out, fmt.Errorf("refusing odd region %q", region)
	}
	var errs []error
	for _, q := range azureIdleQueries {
		if err := c.azureIdleRows(ctx, region, q, out); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", q.product, err))
		}
	}
	return out, errors.Join(errs...)
}

func (c *Client) azureIdleRows(ctx context.Context, region string, q azureIdleQuery, out map[string]float64) error {
	base := c.AzureBase
	if base == "" {
		base = "https://prices.azure.com"
	}
	f := url.Values{"$filter": {fmt.Sprintf("armRegionName eq '%s' and serviceName eq '%s' and productName eq '%s' and priceType eq 'Consumption'", region, q.service, q.product)}}
	next := base + "/api/retail/prices?" + f.Encode()
	for page := 0; page < 10 && next != ""; page++ {
		resp, err := c.get(ctx, next)
		if err != nil {
			return err
		}
		var pg azurePage
		err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&pg)
		resp.Body.Close()
		if err != nil {
			return err
		}
		for _, it := range pg.Items {
			if it.Type != "Consumption" || it.UnitOfMeasure != q.unit || it.CurrencyCode != "USD" || it.RetailPrice <= 0 || it.ProductName != q.product {
				continue
			}
			if q.prefix == azureDiskPrefix && !strings.HasSuffix(it.MeterName, " Disk") { // not the mount or transaction meters
				continue
			}
			key := q.prefix + it.MeterName
			if _, have := out[key]; !have {
				out[key] = it.RetailPrice
			}
		}
		next = pg.NextPageLink
	}
	return nil
}
