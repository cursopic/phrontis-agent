package pricing

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testGCPKey = "AIzaSyTESTKEY-do-not-leak"

// catalogServer serves the real catalog fixture (2026-11-29) and records what it was asked.
func catalogServer(t *testing.T, calls *atomic.Int32, urls *[]string, headers *[]string) *httptest.Server {
	t.Helper()
	body := fixture(t, "gcp-skus.json")
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		*urls = append(*urls, r.URL.String())
		*headers = append(*headers, r.Header.Get("X-Goog-Api-Key"))
		w.Write(body)
	}))
}

// fixturePrice reads the price of the SKU whose description starts with desc, in region, straight from the fixture.
func fixturePrice(t *testing.T, desc, region, usage string) float64 {
	t.Helper()
	var d struct {
		Skus []struct {
			Description    string
			Category       struct{ UsageType string }
			ServiceRegions []string
			PricingInfo    []struct {
				PricingExpression struct {
					TieredRates []struct {
						UnitPrice struct {
							Units string
							Nanos int64
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(fixture(t, "gcp-skus.json"), &d); err != nil {
		t.Fatal(err)
	}
	for _, s := range d.Skus {
		if strings.HasPrefix(s.Description, desc) && s.Category.UsageType == usage && strings.Contains(strings.Join(s.ServiceRegions, ","), region) {
			r := s.PricingInfo[0].PricingExpression.TieredRates
			u := r[len(r)-1].UnitPrice
			units, _ := strconv.ParseInt(u.Units, 10, 64)
			return float64(units) + float64(u.Nanos)/1e9
		}
	}
	t.Fatalf("no SKU %q in %s", desc, region)
	return 0
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestGCPHourly(t *testing.T) {
	var calls atomic.Int32
	var urls, heads []string
	srv := catalogServer(t, &calls, &urls, &heads)
	defer srv.Close()
	dir := t.TempDir()
	at := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	c := &Client{GCPBase: srv.URL, GCPKey: testGCPKey, CacheDir: dir, Now: func() time.Time { return at }}
	ctx := context.Background()
	size := func(typ string, spot bool, cpu int64, gib int64, gpus int64, accel string) Key {
		return GCPKey(Key{"gcp", "europe-west1", typ, spot}, map[string]string{"cloud.google.com/gke-accelerator": accel}, cpu*1000, gib<<30-1000, gpus)
	}
	cases := []struct {
		name string
		k    Key
		want float64
		src  string
	}{
		{"n2-standard-4", size("n2-standard-4", false, 4, 16, 0, ""), 0.213668, "gcp on-demand list price"},
		{"n2-standard-4 spot", size("n2-standard-4", true, 4, 16, 0, ""), 0.047928, "gcp spot list price"},
		{"e2-standard-2", size("e2-standard-2", false, 2, 8, 0, ""), 0.07371546, "gcp on-demand list price"},
		{"n1 + T4", size("n1-standard-4", false, 4, 15, 1, "nvidia-tesla-t4"), 0.559007, "gcp on-demand list price"},
		{"f1-micro", size("f1-micro", false, 1, 1, 0, ""), 0.0086, "gcp on-demand list price"},
		{"g1-small spot", size("g1-small", true, 1, 2, 0, ""), 0.002565, "gcp spot list price"},
	}
	for _, tc := range cases {
		p, src, err := c.Hourly(ctx, tc.k)
		if err != nil || !near(p, tc.want) || src != tc.src {
			t.Errorf("%s: %v %q %v, want %v %q", tc.name, p, src, err, tc.want, tc.src)
		}
	}
	// exact cents per 730-hour month, as the report shows them
	if p, _, _ := c.Hourly(ctx, cases[0].k); math.Round(p*730*100) != 15598 {
		t.Errorf("n2-standard-4 month = %v cents", p*730*100)
	}
	// the SKU prices come from the fixture, not from numbers typed here
	if want := 4*fixturePrice(t, "N2 Instance Core running in", "europe-west1", "OnDemand") + 16*fixturePrice(t, "N2 Instance Ram running in", "europe-west1", "OnDemand"); !near(want, 0.213668) {
		t.Errorf("fixture says %v", want)
	}
	if calls.Load() != 1 {
		t.Errorf("one download expected for every lookup, got %d", calls.Load())
	}
	// the key is a header, never in the URL
	for i, u := range urls {
		if strings.Contains(u, testGCPKey) || strings.Contains(strings.ToLower(u), "key=") || heads[i] != testGCPKey {
			t.Errorf("request %q header %q", u, heads[i])
		}
	}
	// a second process reads the disk cache: no new call, and no key needed
	c2 := &Client{GCPBase: srv.URL, CacheDir: dir, Now: func() time.Time { return at.Add(time.Hour) }}
	if p, _, err := c2.Hourly(ctx, cases[0].k); err != nil || !near(p, 0.213668) || calls.Load() != 1 {
		t.Errorf("cache hit = %v %v, calls %d", p, err, calls.Load())
	}
	// after 24 hours it asks again
	c3 := &Client{GCPBase: srv.URL, GCPKey: testGCPKey, CacheDir: dir, Now: func() time.Time { return at.Add(25 * time.Hour) }}
	if _, _, err := c3.Hourly(ctx, cases[0].k); err != nil || calls.Load() != 2 {
		t.Errorf("stale cache: %v calls %d", err, calls.Load())
	}
}

func TestGCPUnpriced(t *testing.T) {
	var calls atomic.Int32
	var urls, heads []string
	srv := catalogServer(t, &calls, &urls, &heads)
	defer srv.Close()
	c := &Client{GCPBase: srv.URL, GCPKey: testGCPKey}
	k := func(region, typ string, gpus int64, accel string) Key {
		return GCPKey(Key{"gcp", region, typ, false}, map[string]string{"cloud.google.com/gke-accelerator": accel}, 4000, 16<<30, gpus)
	}
	for _, tc := range []struct {
		name string
		k    Key
		want string
	}{
		{"unknown family", k("europe-west1", "c2-standard-4", 0, ""), "not in the supported"},
		{"shared-core e2-small", k("europe-west1", "e2-small", 0, ""), "shared-core"},
		{"e2-micro", k("europe-west1", "e2-micro", 0, ""), "shared-core"},
		{"e2-medium", k("europe-west1", "e2-medium", 0, ""), "shared-core"},
		{"region not in catalog", k("asia-east1", "n2-standard-4", 0, ""), "in the catalog"},
		{"no size", Key{"gcp", "europe-west1", "n2-standard-4", false}, "no size"},
	} {
		if _, _, err := c.Hourly(context.Background(), tc.k); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	// a GPU of a model the catalog mapping lacks, or no label: unpriced, never CPU and RAM only
	for _, accel := range []string{"nvidia-tesla-p4", "nvidia-tesla-a100", ""} {
		if _, _, err := c.Hourly(context.Background(), k("europe-west1", "n1-standard-4", 1, accel)); err == nil || !strings.Contains(err.Error(), "not priced") {
			t.Errorf("gpu %q: %v", accel, err)
		}
	}
	// custom and extended-memory types: unpriced
	for _, typ := range []string{"n2-custom-4-8192", "e2-custom-2-4096", "n2d-custom-4-8192", "n1-custom-2-13312-ext", "n2-custom-4-20480-ext"} {
		if _, _, err := c.Hourly(context.Background(), k("europe-west1", typ, 0, "")); err == nil || !strings.Contains(err.Error(), "custom") {
			t.Errorf("%s: %v", typ, err)
		}
	}
	// without a key, and nothing cached, the node is unpriced with one reason
	if _, _, err := (&Client{GCPBase: srv.URL}).Hourly(context.Background(), k("europe-west1", "n2-standard-4", 0, "")); err == nil || !strings.Contains(err.Error(), "PHRONTIS_GCP_API_KEY") {
		t.Errorf("no key: %v", err)
	}
}

func TestGCPErrorsNeverHoldTheKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a hostile or chatty server that repeats the key it was sent, in the body, a header and the status text
		w.Header().Set("X-Echo", r.Header.Get("X-Goog-Api-Key"))
		http.Error(w, "API key not valid: "+r.Header.Get("X-Goog-Api-Key"), http.StatusForbidden)
	}))
	k := Key{"gcp", "europe-west1", "n2-standard-4.c4.m16", false}
	c := &Client{GCPBase: srv.URL, GCPKey: testGCPKey}
	_, _, err := c.Hourly(context.Background(), k)
	if err == nil || strings.Contains(err.Error(), testGCPKey) || !strings.Contains(err.Error(), "403") {
		t.Fatalf("error = %v", err)
	}
	// a dead server: the transport error names the URL, which has no key either; and the redaction cuts a key that did get in
	srv.Close()
	c = &Client{GCPBase: srv.URL + "/?key=" + testGCPKey, GCPKey: testGCPKey}
	if _, _, err = c.Hourly(context.Background(), k); err == nil || strings.Contains(err.Error(), testGCPKey) {
		t.Fatalf("transport error = %v", err)
	}
	// the failure is remembered: a second node does not call again
	if _, _, err2 := c.Hourly(context.Background(), k); err2 == nil || err2.Error() != err.Error() {
		t.Errorf("retry = %v", err2)
	}
}

func TestGCPRegions(t *testing.T) {
	var calls atomic.Int32
	var urls, heads []string
	srv := catalogServer(t, &calls, &urls, &heads)
	defer srv.Close()
	c := &Client{GCPBase: srv.URL, GCPKey: testGCPKey}
	k := func(region string) Key {
		return GCPKey(Key{"gcp", region, "n2-standard-4", false}, nil, 4000, 16<<30, 0)
	}
	for region, want := range map[string]float64{
		"europe-west1": 0.213668,
		"europe-west4": 4*fixturePrice(t, "N2 Instance Core running in", "europe-west4", "OnDemand") + 16*fixturePrice(t, "N2 Instance Ram running in", "europe-west4", "OnDemand"),
		"europe-west3": 4*fixturePrice(t, "N2 Instance Core running in", "europe-west3", "OnDemand") + 16*fixturePrice(t, "N2 Instance Ram running in", "europe-west3", "OnDemand"),
	} {
		p, err := c.RegionHourly(context.Background(), k(region))
		if err != nil || !near(p, want) {
			t.Errorf("%s: %v %v, want %v", region, p, err, want)
		}
	}
	// a region the catalog response lacks is "not sold", not an error
	if _, err := c.RegionHourly(context.Background(), k("europe-north1")); err != ErrNotSold {
		t.Errorf("europe-north1: %v", err)
	}
}

func TestGCPKeyOf(t *testing.T) {
	if got := BaseType(GCPKey(Key{"gcp", "r", "n1-standard-4", false}, map[string]string{"cloud.google.com/gke-accelerator": "nvidia-l4"}, 4000, 15<<30, 2).Type); got != "n1-standard-4" {
		t.Errorf("BaseType = %q", got)
	}
	if k := GCPKey(Key{"gcp", "r", "n1-standard-4", false}, nil, 4500, 15<<30, 0); k.Type != "n1-standard-4" {
		t.Errorf("fractional vCPU must pass unchanged: %q", k.Type)
	}
	if k, ok := KeyOf("gce://p/z/n", map[string]string{"node.kubernetes.io/instance-type": "n2-standard-4", "topology.kubernetes.io/region": "europe-west1", "cloud.google.com/gke-preemptible": "true"}); !ok || !k.Spot {
		t.Errorf("gke-preemptible: %+v", k)
	}
	if Family("n2-standard-4.c4.m16") != "n2" {
		t.Error("discount family must survive the size suffix")
	}
}

func TestGCPNoRedirectKeepsKey(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Goog-Api-Key") != "" {
			leaked.Add(1)
		}
		w.Write(fixture(t, "gcp-skus.json"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.String(), http.StatusFound)
	}))
	defer srv.Close()
	c := &Client{GCPBase: srv.URL, GCPKey: testGCPKey}
	_, _, err := c.Hourly(context.Background(), GCPKey(Key{"gcp", "europe-west1", "n2-standard-4", false}, nil, 4000, 16<<30, 0))
	if err == nil || leaked.Load() != 0 || strings.Contains(err.Error(), testGCPKey) {
		t.Errorf("err %v, key seen by the other host %d times", err, leaked.Load())
	}
}
