package pricing

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A trimmed copy of the feed's shape (fetched 2026-11-28 for EU (Stockholm)): g5.12xlarge is the real price, the others test the filters.
const awsFeedFixture = `{"manifest":{"source":"ec2-ondemand-without-sec-sel","currencyCode":"USD"},"regions":{"EU (Stockholm)":{
"a":{"price":"6.0159300000","Instance Type":"g5.12xlarge","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required"},
"b":{"price":"0.1000000000","Instance Type":"m5.large","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required"},
"c":{"price":"0.2000000000","Instance Type":"m5.large","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required"},
"d":{"price":"0.3000000000","Instance Type":"c5.large","Operating System":"Windows","Pre Installed S/W":"NA","License Model":"No License required"},
"e":{"price":"0.4000000000","Instance Type":"r5.large","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required","Unit":"Hrs","Tenancy":"Dedicated"},
"f":{"price":"0.5000000000","Instance Type":"t3.large","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required","Unit":"Quantity"}}}}`

func TestRegionHourlyAWS(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !strings.HasSuffix(r.URL.EscapedPath(), "/EU%20%28Stockholm%29/Linux/index.json") && !strings.HasSuffix(r.URL.Path, "/EU (Stockholm)/Linux/index.json") {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(awsFeedFixture))
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	c := &Client{AWSFeedBase: srv.URL, CacheDir: t.TempDir(), Now: func() time.Time { return now }}
	ctx := context.Background()
	k := Key{"aws", "eu-north-1", "g5.12xlarge", false}
	if p, err := c.RegionHourly(ctx, k); err != nil || p != 6.01593 {
		t.Fatalf("got %v %v", p, err)
	}
	if _, err := c.RegionHourly(ctx, Key{"aws", "eu-north-1", "c5.large", false}); !errors.Is(err, ErrNotSold) { // Windows row only
		t.Errorf("windows-only type: %v", err)
	}
	if _, err := c.RegionHourly(ctx, Key{"aws", "eu-north-1", "m5.large", false}); !errors.Is(err, ErrNotSold) { // two prices: unpriced, never guessed
		t.Errorf("conflicting prices: %v", err)
	}
	if _, err := c.RegionHourly(ctx, Key{"aws", "eu-north-1", "g5.12xlarge", true}); err == nil {
		t.Error("aws spot has no public list")
	}
	// A second client reads the disk cache: one download per region per day.
	c2 := &Client{AWSFeedBase: srv.URL, CacheDir: c.CacheDir, Now: func() time.Time { return now.Add(time.Hour) }}
	if p, err := c2.RegionHourly(ctx, k); err != nil || p != 6.01593 || hits.Load() != 1 {
		t.Errorf("cache: %v %v hits=%d", p, err, hits.Load())
	}
	// After a day it fetches again; a failing feed is an error, not a price.
	srv.Close()
	c3 := &Client{AWSFeedBase: srv.URL, CacheDir: c.CacheDir, Now: func() time.Time { return now.Add(25 * time.Hour) }}
	if _, err := c3.RegionHourly(ctx, k); err == nil {
		t.Error("stale cache and dead feed must fail")
	}
	if _, err := c.RegionHourly(ctx, Key{"aws", "eu-central-2", "m5.large", false}); err == nil { // Zurich is not in the table
		t.Error("unknown region must fail")
	}
}

func TestRegionHourlyAzureCachesAndNotSold(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Write([]byte(`{"Items":[{"retailPrice":0.115,"unitOfMeasure":"1 Hour","currencyCode":"USD","type":"Consumption","productName":"Virtual Machines Dsv5 Series","skuName":"D2s v5"}]}`))
	}))
	defer srv.Close()
	c := &Client{AzureBase: srv.URL}
	k := Key{"azure", "swedencentral", "Standard_D2s_v5", false}
	for i := 0; i < 2; i++ {
		if p, err := c.RegionHourly(context.Background(), k); err != nil || p != 0.115 {
			t.Fatalf("got %v %v", p, err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("hits=%d, want 1", hits.Load())
	}
	if _, err := c.RegionHourly(context.Background(), Key{"azure", "swedencentral", "Standard_D2s_v5", true}); !errors.Is(err, ErrNotSold) { // no spot row in the fixture
		t.Errorf("spot: %v", err)
	}
}

func TestParseAWSFeedGuards(t *testing.T) {
	got, err := parseAWSFeed(strings.NewReader(awsFeedFixture), "EU (Stockholm)")
	if err != nil || got["g5.12xlarge"] != 6.01593 {
		t.Fatalf("%v %v", got, err)
	}
	for _, typ := range []string{"r5.large", "t3.large"} { // dedicated tenancy, non-hourly unit: dropped
		if _, ok := got[typ]; ok {
			t.Errorf("%s must be dropped", typ)
		}
	}
	for _, bad := range []string{`{"regions":{"L":{}}}`, `{"manifest":{"source":"other","currencyCode":"USD"},"regions":{"L":{"a":{"price":"1","Instance Type":"x","Operating System":"Linux","Pre Installed S/W":"NA","License Model":"No License required"}}}}`, `{"manifest":{"source":"ec2-ondemand-without-sec-sel","currencyCode":"EUR"},"regions":{}}`} {
		if _, err := parseAWSFeed(strings.NewReader(bad), "L"); err == nil {
			t.Errorf("must fail: %s", bad)
		}
	}
}
