package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testdata/oci-products.json is Oracle's real price list (fetched 2026-11-28), trimmed to the part numbers used here.
func TestParseOCI(t *testing.T) {
	f, err := os.Open("testdata/oci-products.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := parseOCI(f)
	if err != nil {
		t.Fatal(err)
	}
	if got["B93113"] != 0.025 || got["B93114"] != 0.0015 || got["B88514"] != 0.0638 {
		t.Errorf("got %v", got)
	}
	if _, ok := got["B93297"]; ok { // A1 has a free tier: tiered rows are not priced
		t.Error("tiered A1 price must be dropped")
	}
	if _, err := parseOCI(strings.NewReader(`{"items":[]}`)); err == nil {
		t.Error("an empty list must be an error")
	}
}

func TestOCIKeyAndKeyOf(t *testing.T) {
	labels := map[string]string{"node.kubernetes.io/instance-type": "VM.Standard.E4.Flex", "topology.kubernetes.io/region": "eu-frankfurt-1"}
	for _, pid := range []string{"oci://ocid1.instance.oc1.eu-frankfurt-1.x", "ocid1.instance.oc1.eu-frankfurt-1.x"} {
		k, ok := KeyOf(pid, labels)
		if !ok || k.Provider != "oci" || k.Type != "VM.Standard.E4.Flex" || k.Region != "eu-frankfurt-1" {
			t.Fatalf("%s: %+v %v", pid, k, ok)
		}
	}
	k, _ := KeyOf("oci://x", labels)
	for _, tc := range []struct {
		milli, mem int64
		want       string
	}{
		{8000, 63<<30 + 1<<29, "VM.Standard.E4.Flex.4ocpu.64gb"},
		{4000, 24 << 30, "VM.Standard.E4.Flex.2ocpu.24gb"},
		{8000, 0, "VM.Standard.E4.Flex"},        // no memory seen: stays bare, then unpriced
		{3000, 16 << 30, "VM.Standard.E4.Flex"}, // odd vCPU count cannot be whole OCPUs
	} {
		if got := OCIKey(k, tc.milli, tc.mem).Type; got != tc.want {
			t.Errorf("%d/%d: got %s, want %s", tc.milli, tc.mem, got, tc.want)
		}
	}
	aws := Key{Provider: "aws", Type: "m5.large"}
	if OCIKey(aws, 8000, 1<<34) != aws {
		t.Error("only OCI keys are sized")
	}
}

const ociSource = "oci on-demand (preemptible capacity not detected)"

func TestOCIHourly(t *testing.T) {
	b, err := os.ReadFile("testdata/oci-products.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/pls/apex/cetools/api/v1/products/" || r.URL.Query().Get("currencyCode") != "USD" {
			t.Errorf("bad request %s", r.URL)
		}
		w.Write(b)
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	c := &Client{OCIBase: srv.URL, CacheDir: t.TempDir(), Now: func() time.Time { return now }}
	for _, tc := range []struct {
		typ  string
		want float64
		bad  bool
	}{
		{"VM.Standard.E4.Flex.4ocpu.64gb", 0.196, false}, // 4*0.025 + 64*0.0015
		{"VM.Standard.E5.Flex.2ocpu.16gb", 0.092, false}, // 2*0.03 + 16*0.002
		{"VM.Standard.A2.Flex.2ocpu.12gb", 0.052, false}, // 2*0.014 + 12*0.002
		{"VM.Standard.A4.Flex.1ocpu.6gb", 0.03, false},   // 0.0138 + 6*0.0027 = 0.0300
		{"VM.Standard2.4", 0.2552, false},                // 4*0.0638, memory included
		{"VM.Standard.E2.1.Micro", 0, true},              // free micro shape: no price
		{"VM.Standard.A1.Flex.4ocpu.24gb", 0, true},      // A1 not priced
		{"VM.Standard.E4.Flex", 0, true},                 // no size
		{"BM.Standard.E4.128", 0, true},
	} {
		got, src, err := c.Hourly(context.Background(), Key{Provider: "oci", Region: "eu-frankfurt-1", Type: tc.typ})
		if tc.bad != (err != nil) || (!tc.bad && (got != tc.want || src != ociSource)) {
			t.Errorf("%s: got %v %q %v, want %v bad=%v", tc.typ, got, src, err, tc.want, tc.bad)
		}
	}
	// Another region costs nothing more: one download, kept in memory and on disk.
	if _, _, err := c.Hourly(context.Background(), Key{Provider: "oci", Region: "us-ashburn-1", Type: "VM.Standard.E4.Flex.1ocpu.8gb"}); err != nil {
		t.Fatal(err)
	}
	c2 := &Client{OCIBase: srv.URL, CacheDir: c.CacheDir, Now: func() time.Time { return now.Add(time.Hour) }}
	if _, _, err := c2.Hourly(context.Background(), Key{Provider: "oci", Region: "us-ashburn-1", Type: "VM.Standard.E4.Flex.1ocpu.8gb"}); err != nil || hits.Load() != 1 {
		t.Fatalf("disk cache: hits %d, err %v", hits.Load(), err)
	}
	c3 := &Client{OCIBase: srv.URL, CacheDir: c.CacheDir, Now: func() time.Time { return now.Add(25 * time.Hour) }}
	if _, _, err := c3.Hourly(context.Background(), Key{Provider: "oci", Region: "us-ashburn-1", Type: "VM.Standard.E4.Flex.1ocpu.8gb"}); err != nil || hits.Load() != 2 {
		t.Fatalf("stale cache must refetch: hits %d, err %v", hits.Load(), err)
	}
}

func TestOCIARMFactorAndOddCPU(t *testing.T) {
	for _, shape := range []string{"VM.Standard.A2.Flex", "VM.Standard.A4.Flex"} {
		k := Key{Provider: "oci", Region: "r", Type: shape}
		if got := OCIKey(k, 4000, 24<<30).Type; got != shape+".2ocpu.24gb" { // 2 vCPU per OCPU, as on x86
			t.Errorf("%s: 4 vCPU gave %s", shape, got)
		}
		odd := OCIKey(k, 3000, 24<<30)
		if odd.Type != shape {
			t.Errorf("%s: 3 vCPU must stay unsized, got %s", shape, odd.Type)
		}
		_, _, err := (&Client{}).ociHourly(context.Background(), odd)
		if err == nil || !strings.Contains(err.Error(), "whole number of OCPUs") {
			t.Errorf("%s: odd vCPU must give a clear error, got %v", shape, err)
		}
	}
}

func TestOCIFailedFetchIsCached(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	c := &Client{OCIBase: srv.URL, Now: func() time.Time { return now }}
	k := Key{Provider: "oci", Region: "r", Type: "VM.Standard.E4.Flex.1ocpu.8gb"}
	for i := 0; i < 5; i++ {
		if _, _, err := c.Hourly(context.Background(), k); err == nil {
			t.Fatal("want an error")
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("a failed fetch must be cached: %d hits", hits.Load())
	}
	now = now.Add(11 * time.Minute)
	c.Hourly(context.Background(), k)
	if hits.Load() != 2 {
		t.Fatalf("after the retry window it must fetch again: %d hits", hits.Load())
	}
}
