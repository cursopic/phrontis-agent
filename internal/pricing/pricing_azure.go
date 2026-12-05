package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
)

type azurePage struct {
	Items []struct {
		RetailPrice   float64
		UnitOfMeasure string
		CurrencyCode  string
		Type          string
		ProductName   string
		SkuName       string
		MeterName     string
	}
	NextPageLink string
}

func (c *Client) azure(ctx context.Context, k Key) (float64, string, error) {
	base := c.AzureBase
	if base == "" {
		base = "https://prices.azure.com"
	}
	q := url.Values{"$filter": {fmt.Sprintf("serviceName eq 'Virtual Machines' and armRegionName eq '%s' and armSkuName eq '%s' and priceType eq 'Consumption'", k.Region, k.Type)}}
	next := base + "/api/retail/prices?" + q.Encode()
	for page := 0; page < 10 && next != ""; page++ {
		resp, err := c.get(ctx, next)
		if err != nil {
			return 0, "", err
		}
		var pg azurePage
		err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&pg)
		resp.Body.Close()
		if err != nil {
			return 0, "", err
		}
		for _, it := range pg.Items {
			if it.Type == "Consumption" && it.UnitOfMeasure == "1 Hour" && it.CurrencyCode == "USD" && !strings.Contains(it.ProductName, "Windows") &&
				!strings.HasSuffix(it.SkuName, " Low Priority") && strings.HasSuffix(it.SkuName, " Spot") == k.Spot {
				if k.Spot {
					return it.RetailPrice, "azure spot", nil
				}
				return it.RetailPrice, "azure on-demand", nil
			}
		}
		next = pg.NextPageLink
	}
	return 0, "", fmt.Errorf("no azure price for %s in %s", k.Type, k.Region)
}
