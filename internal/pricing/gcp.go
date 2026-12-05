package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GKE node prices come from the Cloud Billing Catalog API v1 (Compute Engine service 6F81-5844-456A), which needs an API key
// (https://docs.cloud.google.com/billing/v1/how-tos/catalog-api, checked 2026-11-29). The key is sent only in the
// X-Goog-Api-Key header, never in the URL, and is cut out of every error text. Matching rules come from a real response of
// 2026-11-29 (testdata/gcp-skus.json): a SKU belongs to a region when serviceRegions lists it, never by description text.
//
// Node price = vCPU x the family's CPU SKU + GiB x its RAM SKU (+ GPUs x the GPU SKU), OnDemand or Preemptible (spot), list price.
// shortcut: families beyond the ones below, custom machine types, committed use and sustained use are not priced; add a family when
// the catalog shows its "<Family> Instance Core/Ram" SKUs.
// shortcut: memory is the node's capacity rounded up to whole GiB, off by up to a few percent either way (n1-standard-1, 3.75 GiB, is
// priced +7%, as 4 GiB); upgrade by reading the machine type's exact memory when that matters.

// gcpFamily maps the machine type's prefix to the SKU description's family name (checked in the fixture on 2026-11-29).
var gcpFamily = map[string]string{
	"e2": "E2", "n2": "N2", "n2d": "N2D AMD", "c3": "C3", "n4": "N4", "n1": "N1 Predefined", "t2d": "T2D AMD", "a2": "A2", "g2": "G2",
}

// gcpGPU maps the GKE accelerator label (cloud.google.com/gke-accelerator) to the SKU description's GPU name.
var gcpGPU = map[string]string{"nvidia-tesla-t4": "Nvidia Tesla T4 GPU", "nvidia-l4": "Nvidia L4 GPU"}

// gcpWhole are the machine types sold as one SKU. e2-micro, e2-small and e2-medium have no SKU of their own in the catalog, and
// Google says they have "a predefined price that includes both vCPUs and memory" (not vCPU x CPU price):
// https://docs.cloud.google.com/compute/docs/general-purpose-machines (shared-core, Billing; checked 2026-11-29). They stay unpriced.
var gcpWhole = map[string]string{"f1-micro": "Micro Instance with burstable CPU", "g1-small": "Small Instance with 1 VCPU"}

const gcpCatalogPath = "/v1/services/6F81-5844-456A/skus?pageSize=5000&currencyCode=USD"

// gcpTypeRe is a GCP node's Key.Type: the machine type plus what the price depends on, ".c<vCPU>.m<GiB>[.g<GPUs>[.<accelerator>]]".
var gcpTypeRe = regexp.MustCompile(`^([a-z0-9]+(?:-[a-z0-9]+)*)\.c(\d+)\.m(\d+)(?:\.g(\d+)(?:\.([a-z0-9-]+))?)?$`)

// GCPKey gives a GCP key the node's size, GPU count and accelerator label, because the price depends on them (as OCIKey does).
// Other keys, and sizes that are not whole vCPUs, pass unchanged (the lookup then says the size is unknown).
func GCPKey(k Key, labels map[string]string, milliCPU, memBytes, gpus int64) Key {
	if k.Provider != "gcp" || milliCPU <= 0 || milliCPU%1000 != 0 || memBytes <= 0 {
		return k
	}
	k.Type = fmt.Sprintf("%s.c%d.m%d", k.Type, milliCPU/1000, int64(math.Ceil(float64(memBytes)/(1<<30))))
	if gpus > 0 {
		k.Type += fmt.Sprintf(".g%d", gpus)
		if a := labels["cloud.google.com/gke-accelerator"]; typeRe.MatchString(a) && !strings.Contains(a, ".") {
			k.Type += "." + a
		}
	}
	return k
}

// BaseType is the machine type without the size suffix GCPKey adds ("n2-standard-4.c4.m16" is "n2-standard-4"), for display.
func BaseType(t string) string {
	if m := gcpTypeRe.FindStringSubmatch(t); m != nil {
		return m[1]
	}
	return t
}

// gcpCache is the catalog as kept: region -> "<OnDemand|Preemptible>|<cpu|ram|gpu|whole>|<name>" -> USD per unit-hour.
type gcpCache struct {
	FetchedAt time.Time
	Regions   map[string]map[string]float64
}

type gcpPage struct {
	Skus []struct {
		Description    string
		Category       struct{ ResourceGroup, UsageType string }
		ServiceRegions []string
		PricingInfo    []struct {
			PricingExpression struct {
				UsageUnit   string
				TieredRates []struct {
					UnitPrice struct {
						CurrencyCode string
						Units        string
						Nanos        int64
					}
				}
			}
		}
	}
	NextPageToken string
}

func gcpFamilyKnown(fam string) bool {
	for _, f := range gcpFamily {
		if f == fam {
			return true
		}
	}
	return false
}

// gcpKind turns a SKU into its cache key and the unit it must be priced in; false means the SKU is not used.
func gcpKind(desc, group, usage, unit string) (string, bool) {
	spot := usage == "Preemptible"
	if !spot && usage != "OnDemand" {
		return "", false
	}
	d := desc
	if spot {
		var ok bool
		if d, ok = strings.CutPrefix(d, "Spot Preemptible "); !ok {
			return "", false
		}
	}
	switch group {
	case "CPU", "N1Standard", "RAM":
		for _, part := range [...]struct{ suffix, kind, unit string }{{" Instance Core running in ", "cpu", "h"}, {" Instance Ram running in ", "ram", "GiBy.h"}} {
			if fam, _, ok := strings.Cut(d, part.suffix); ok && unit == part.unit && gcpFamilyKnown(fam) { // "E2 Custom", Sole Tenancy and the like are not families
				return usage + "|" + part.kind + "|" + fam, true
			}
		}
	case "GPU":
		if unit != "h" {
			return "", false
		}
		if i := strings.Index(d, " attached to Spot Preemptible VMs running in "); spot && i > 0 {
			return usage + "|gpu|" + d[:i], true
		}
		if i := strings.Index(d, " running in "); !spot && i > 0 {
			return usage + "|gpu|" + d[:i], true
		}
	case "F1Micro", "G1Small":
		for name, prefix := range gcpWhole {
			if unit == "h" && strings.HasPrefix(d, prefix+" running in ") {
				return usage + "|whole|" + name, true
			}
		}
	}
	return "", false
}

// parseGCP merges one page of the catalog into regions. A key with two different prices in a region is dropped (never guessed).
func parseGCP(r io.Reader, regions map[string]map[string]float64, bad map[string]bool) (string, error) {
	var pg gcpPage
	if err := json.NewDecoder(io.LimitReader(r, 64<<20)).Decode(&pg); err != nil {
		return "", err
	}
	for _, s := range pg.Skus {
		if len(s.PricingInfo) == 0 || len(s.PricingInfo[0].PricingExpression.TieredRates) == 0 {
			continue
		}
		pe := s.PricingInfo[0].PricingExpression
		key, ok := gcpKind(s.Description, s.Category.ResourceGroup, s.Category.UsageType, pe.UsageUnit)
		up := pe.TieredRates[len(pe.TieredRates)-1].UnitPrice
		units, err := strconv.ParseInt(up.Units, 10, 64)
		if !ok || up.CurrencyCode != "USD" || err != nil {
			continue
		}
		p := float64(units) + float64(up.Nanos)/1e9
		for _, reg := range s.ServiceRegions {
			if !regionRe.MatchString(reg) {
				continue
			}
			if regions[reg] == nil {
				regions[reg] = map[string]float64{}
			}
			if old, dup := regions[reg][key]; (dup && old != p) || bad[reg+key] || p <= 0 {
				bad[reg+key] = true
				delete(regions[reg], key)
				continue
			}
			regions[reg][key] = p
		}
	}
	return pg.NextPageToken, nil
}

// gcpRetry is how long a failed catalog fetch is reused, so a bad key costs one call, not one per node type.
const gcpRetry = 10 * time.Minute

func (c *Client) gcpRedact(err error) error {
	s := err.Error()
	if c.GCPKey != "" {
		s = strings.ReplaceAll(s, c.GCPKey, "[key]")
		s = strings.ReplaceAll(s, url.QueryEscape(c.GCPKey), "[key]")
	}
	return errors.New(s)
}

func (c *Client) gcpCatalog(ctx context.Context) (map[string]map[string]float64, error) {
	c.gcpMu.Lock()
	defer c.gcpMu.Unlock()
	if c.gcp.Regions != nil && c.now().Sub(c.gcp.FetchedAt) < cacheTTL {
		return c.gcp.Regions, nil
	}
	if c.gcpErr != nil && c.now().Sub(c.gcpErrAt) < gcpRetry {
		return nil, c.gcpErr
	}
	var file string
	if c.CacheDir != "" {
		file = filepath.Join(c.CacheDir, "gcp-skus.json")
		if b, err := os.ReadFile(file); err == nil {
			var gc gcpCache
			if json.Unmarshal(b, &gc) == nil && len(gc.Regions) > 0 && !gc.FetchedAt.After(c.now()) && c.now().Sub(gc.FetchedAt) < cacheTTL {
				c.gcp = gc
				return gc.Regions, nil
			}
		}
	}
	if c.GCPKey == "" {
		return nil, errors.New("gcp prices need a Cloud Billing Catalog API key in PHRONTIS_GCP_API_KEY (restricted to the Cloud Billing API)")
	}
	gc, err := c.gcpFetch(ctx)
	if err != nil {
		c.gcpErr, c.gcpErrAt = c.gcpRedact(err), c.now()
		return nil, c.gcpErr
	}
	c.gcp = gc
	if file != "" { // a cache that cannot be written only costs the next run a download
		if b, err := json.Marshal(gc); err == nil && os.MkdirAll(c.CacheDir, 0o755) == nil {
			writeAtomic(file, b)
		}
	}
	return gc.Regions, nil
}

func (c *Client) gcpFetch(ctx context.Context) (gcpCache, error) {
	base := c.GCPBase
	if base == "" {
		base = "https://cloudbilling.googleapis.com"
	}
	h := c.HTTP
	if h == nil {
		h = defaultHTTP
	}
	hc := *h // a copy that refuses redirects: Go would re-send X-Goog-Api-Key to the other host
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	h = &hc
	regions, bad, token := map[string]map[string]float64{}, map[string]bool{}, ""
	for page := 0; page < 20; page++ {
		u := base + gcpCatalogPath
		if token != "" {
			u += "&pageToken=" + url.QueryEscape(token)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return gcpCache{}, err
		}
		req.Header.Set("X-Goog-Api-Key", c.GCPKey)
		resp, err := h.Do(req)
		if err != nil {
			return gcpCache{}, err
		}
		if resp.StatusCode/100 != 2 { // the body is never read into the error: it may repeat the request
			resp.Body.Close()
			return gcpCache{}, fmt.Errorf("Cloud Billing Catalog answered %s (check PHRONTIS_GCP_API_KEY and that the key allows the Cloud Billing API)", resp.Status)
		}
		token, err = parseGCP(resp.Body, regions, bad)
		resp.Body.Close()
		if err != nil {
			return gcpCache{}, fmt.Errorf("cloud billing catalog: %w", err)
		}
		if token == "" {
			if len(regions) == 0 {
				return gcpCache{}, errors.New("cloud billing catalog has no Compute prices")
			}
			return gcpCache{c.now(), regions}, nil
		}
	}
	return gcpCache{}, errors.New("cloud billing catalog has too many pages")
}

// gcpHourly prices one node: see the comment at the top of this file.
func (c *Client) gcpHourly(ctx context.Context, k Key) (float64, string, error) {
	m := gcpTypeRe.FindStringSubmatch(k.Type)
	if m == nil {
		return 0, "", fmt.Errorf("no size for %s: cannot price it", k.Type)
	}
	machine, _, _ := strings.Cut(m[1], "-")
	if strings.Contains(m[1], "-custom-") || strings.Contains(m[1], "-ext") {
		return 0, "", fmt.Errorf("%s is a custom or extended-memory machine type: its price has a surcharge the catalog does not state per type, so it is not priced", m[1])
	}
	vcpu, _ := strconv.ParseFloat(m[2], 64)
	gib, _ := strconv.ParseFloat(m[3], 64)
	gpus, _ := strconv.ParseFloat(m[4], 64)
	if machine == "e2" && (m[1] == "e2-micro" || m[1] == "e2-small" || m[1] == "e2-medium") {
		return 0, "", fmt.Errorf("%s is shared-core: Google gives it one predefined price that the catalog has no SKU for, so it is not priced", m[1])
	}
	regions, err := c.gcpCatalog(ctx)
	if err != nil {
		return 0, "", err
	}
	reg := regions[k.Region]
	use, label := "OnDemand", "gcp on-demand list price"
	if k.Spot {
		use, label = "Preemptible", "gcp spot list price"
	}
	get := func(kind, name string) (float64, bool) {
		p, ok := reg[use+"|"+kind+"|"+name]
		return p, ok
	}
	if name := m[1]; gcpWhole[name] != "" {
		if p, ok := get("whole", name); ok {
			return p, label, nil
		}
		return 0, "", fmt.Errorf("no %s price for %s in %s in the catalog", use, name, k.Region)
	}
	family := gcpFamily[machine]
	if family == "" {
		return 0, "", fmt.Errorf("no price for family %q: it is not in the supported GCP families", machine)
	}
	cpu, ok1 := get("cpu", family)
	ram, ok2 := get("ram", family)
	if !ok1 || !ok2 {
		return 0, "", fmt.Errorf("no %s price for %s in %s in the catalog", use, family, k.Region)
	}
	h := vcpu*cpu + gib*ram
	if gpus > 0 {
		name := gcpGPU[m[5]]
		if name == "" {
			return 0, "", fmt.Errorf("%s has GPUs (accelerator %q) whose model is not priced: only T4 and L4 are, so the node is not priced", m[1], m[5])
		}
		p, ok := get("gpu", name)
		if !ok {
			return 0, "", fmt.Errorf("no %s price for %s in %s in the catalog", use, name, k.Region)
		}
		h += gpus * p
	}
	return h, label, nil
}
