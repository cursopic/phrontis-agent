package pricing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type azRow struct {
	RetailPrice   float64 `json:"retailPrice"`
	UnitOfMeasure string  `json:"unitOfMeasure"`
	CurrencyCode  string  `json:"currencyCode"`
	Type          string  `json:"type"`
	ProductName   string  `json:"productName"`
	MeterName     string  `json:"meterName"`
}

// The rows are the ones the API returned on 2026-11-28 for westeurope (and the rows that must be skipped: mounts, operations, EUR, reservations).
func azureServer(t *testing.T, fail string) *Client {
	t.Helper()
	disk := func(p, m string, price float64, unit string) azRow { return azRow{price, unit, "USD", "Consumption", p, m} }
	rows := map[string][]azRow{
		"Premium SSD Managed Disks": {disk("Premium SSD Managed Disks", "P10 LRS Disk", 21.68, "1/Month"), disk("Premium SSD Managed Disks", "P10 LRS Disk Mount", 1.18, "1/Month"),
			disk("Premium SSD Managed Disks", "P10 LRS Disk Operations", 0.002, "10K"), {19.9, "1/Month", "EUR", "Consumption", "Premium SSD Managed Disks", "P1 LRS Disk"},
			{3, "1/Month", "USD", "Reservation", "Premium SSD Managed Disks", "P4 LRS Disk"}},
		"Standard SSD Managed Disks": {disk("Standard SSD Managed Disks", "E10 LRS Disk", 9.6, "1/Month"), disk("Standard SSD Managed Disks", "E10 ZRS Disk", 14.4, "1/Month")},
		"Standard HDD Managed Disks": {disk("Standard HDD Managed Disks", "S10 LRS Disk", 5.888, "1/Month")},
		"IP Addresses": {disk("IP Addresses", "Standard IPv4 Static Public IP", 0.005, "1 Hour"), disk("IP Addresses", "Basic IPv4 Static Public IP", 0.0036, "1 Hour"),
			disk("IP Addresses", "Basic IPv4 Dynamic Public IP", 0.004, "1 Hour")},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f := r.URL.Query().Get("$filter")
		if !strings.Contains(f, "armRegionName eq 'westeurope'") || !strings.Contains(f, "priceType eq 'Consumption'") {
			t.Errorf("filter %q", f)
		}
		for p, rs := range rows {
			if strings.Contains(f, "productName eq '"+p+"'") {
				if p == fail {
					http.Error(w, "down", 500)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"Items": rs, "NextPageLink": nil})
				return
			}
		}
		t.Errorf("unexpected query %q", f)
	}))
	t.Cleanup(srv.Close)
	return &Client{AzureBase: srv.URL}
}

func TestAzureIdlePrices(t *testing.T) {
	got, err := azureServer(t, "").AzureIdle(context.Background(), "westeurope")
	want := map[string]float64{"disk:P10 LRS Disk": 21.68, "disk:E10 LRS Disk": 9.6, "disk:E10 ZRS Disk": 14.4, "disk:S10 LRS Disk": 5.888,
		"ip:Standard IPv4 Static Public IP": 0.005, "ip:Basic IPv4 Static Public IP": 0.0036, "ip:Basic IPv4 Dynamic Public IP": 0.004}
	if err != nil || len(got) != len(want) {
		t.Fatalf("got %v, %v", got, err)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

// A query that is down leaves only its own keys unpriced.
func TestAzureIdleMissingSource(t *testing.T) {
	got, err := azureServer(t, "IP Addresses").AzureIdle(context.Background(), "westeurope")
	if err == nil || got["disk:P10 LRS Disk"] != 21.68 || got[AzureIPKey("Standard")] != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := azureServer(t, "").AzureIdle(context.Background(), "we/../x"); err == nil || len(got) != 0 {
		t.Errorf("odd region: %v %v", got, err)
	}
}

func TestAzureKeys(t *testing.T) {
	for _, c := range []struct {
		sku string
		gib int
		key string
	}{
		{"Premium_LRS", 128, "disk:P10 LRS Disk"}, {"Premium_LRS", 100, "disk:P10 LRS Disk"}, {"Premium_LRS", 129, "disk:P15 LRS Disk"}, {"Premium_LRS", 1, ""},
		{"StandardSSD_LRS", 128, "disk:E10 LRS Disk"}, {"StandardSSD_ZRS", 128, "disk:E10 ZRS Disk"}, {"Standard_LRS", 128, "disk:S10 LRS Disk"},
		{"Premium_LRS", 40000, ""}, {"UltraSSD_LRS", 128, ""}, {"PremiumV2_LRS", 128, ""}, {"", 128, ""}, {"Premium_LRS", 0, ""},
	} {
		want := c.key
		if c.sku == "Premium_LRS" && c.gib == 1 {
			want = "disk:P1 LRS Disk"
		}
		if got := AzureDiskKey(c.sku, c.gib); got != want {
			t.Errorf("AzureDiskKey(%q, %d) = %q, want %q", c.sku, c.gib, got, want)
		}
	}
	if AzureIPKey("Standard") != "ip:Standard IPv4 Static Public IP" || AzureIPKey("Basic") != "ip:Basic IPv4 Static Public IP" || AzureIPKey("Global") != "" {
		t.Error("IP keys")
	}
}
