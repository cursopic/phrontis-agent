package pricing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
)

// Oracle Cloud (OKE) node prices come from Oracle's public list-price JSON (documented at
// docs.oracle.com/en-us/iaas/Content/Billing/Tasks/signingup_topic-Estimating_Costs.htm, no key). Oracle prices every
// public region the same (oracle.com/cloud/pricing), so the region label is not used.
// Flexible shapes bill per OCPU-hour plus per GB-hour of memory; fixed shapes per OCPU-hour with memory included.
// shortcut: on-demand only: Oracle's page prices preemptible at 50% but gives no part number, and no documented OKE node label shows it,
// so the source says preemptible capacity is not detected;
// A1 (tiered free allowance), Ax, DenseIO, GPU and bare-metal shapes stay unpriced; add them when users ask.

// ociFlex maps a flexible shape to its OCPU and memory part numbers (names checked in the JSON on 2026-11-28).
var ociFlex = map[string][2]string{
	"VM.Standard.E3.Flex": {"B92306", "B92307"},
	"VM.Standard.E4.Flex": {"B93113", "B93114"},
	"VM.Standard.E5.Flex": {"B97384", "B97385"},
	"VM.Standard.E6.Flex": {"B111129", "B111130"},
	"VM.Standard3.Flex":   {"B94176", "B94177"}, // Intel "Standard - X9"
	"VM.Optimized3.Flex":  {"B93311", "B93312"}, // "Optimized - X9"
	"VM.Standard.A2.Flex": {"B109529", "B109530"},
	"VM.Standard.A4.Flex": {"B112145", "B112146"},
}

// ociFixed maps a fixed shape family ("VM.Standard2.4" is family VM.Standard2, 4 OCPUs) to its per-OCPU part number.
var ociFixed = map[string]string{"VM.Standard1": "B88317", "VM.Standard2": "B88514", "VM.Standard.E2": "B90425", "VM.Standard.B1": "B91120"}

var (
	ociFixedRe = regexp.MustCompile(`^(VM\.Standard(?:1|2|\.E2|\.B1))\.(\d+)$`)
	ociSizedRe = regexp.MustCompile(`^(.+\.Flex)\.(\d+)ocpu\.(\d+)gb$`)
)

// Every flexible shape above has 2 vCPU per OCPU: x86 and Arm A2/A4 (A1 has 1, but is not priced). Source, checked 2026-11-28:
// docs.oracle.com/en-us/iaas/Content/Compute/References/computeshapes.htm ("1 OCPU on Arm A2 and A4 = 2 vCPUs; 1 OCPU on x86 = 2 vCPUs").
const ociVCPUPerOCPU = 2

// OCIKey gives a flexible shape the size of the node, because the price depends on it: "VM.Standard.E4.Flex" with 8 vCPU
// and 63.4 GiB of capacity becomes "VM.Standard.E4.Flex.4ocpu.64gb". Memory is the capacity rounded up to a whole GB, a
// few percent under the shape's size (the kernel keeps some), so the price is a lower bound. Other keys pass unchanged.
func OCIKey(k Key, milliCPU, memBytes int64) Key {
	if k.Provider != "oci" {
		return k
	}
	if _, ok := ociFlex[k.Type]; ok && milliCPU > 0 && milliCPU%(1000*ociVCPUPerOCPU) == 0 && memBytes > 0 {
		k.Type = fmt.Sprintf("%s.%docpu.%dgb", k.Type, milliCPU/(1000*ociVCPUPerOCPU), int64(math.Ceil(float64(memBytes)/(1<<30))))
	}
	return k
}

type ociPage struct {
	Items []struct {
		PartNumber                string
		CurrencyCodeLocalizations []struct {
			CurrencyCode string
			Prices       []struct {
				Model    string
				Value    float64
				RangeMin *float64
			}
		}
	}
}

type ociCache struct {
	FetchedAt time.Time
	Prices    map[string]float64 // part number -> USD, flat (untiered) pay-as-you-go prices only
}

// parseOCI keeps the flat USD pay-as-you-go price of every part number; tiered rows (A1's free allowance) are dropped.
func parseOCI(r io.Reader) (map[string]float64, error) {
	var pg ociPage
	if err := json.NewDecoder(io.LimitReader(r, 32<<20)).Decode(&pg); err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, it := range pg.Items {
		for _, l := range it.CurrencyCodeLocalizations {
			if l.CurrencyCode != "USD" || len(l.Prices) != 1 || l.Prices[0].Model != "PAY_AS_YOU_GO" || l.Prices[0].RangeMin != nil {
				continue
			}
			if v := l.Prices[0].Value; v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
				out[it.PartNumber] = v
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("oci price list has no USD prices")
	}
	return out, nil
}

func (c *Client) ociPrices(ctx context.Context) (map[string]float64, error) {
	c.ociMu.Lock()
	defer c.ociMu.Unlock()
	if c.oci.Prices != nil {
		return c.oci.Prices, nil
	}
	if c.ociErr != nil && c.now().Sub(c.ociErrAt) < ociRetry { // a dead network must not stall every node type
		return nil, c.ociErr
	}
	var file string
	if c.CacheDir != "" {
		file = filepath.Join(c.CacheDir, "oci-products.json")
		if b, err := os.ReadFile(file); err == nil {
			var oc ociCache
			if json.Unmarshal(b, &oc) == nil && len(oc.Prices) > 0 && !oc.FetchedAt.After(c.now()) && c.now().Sub(oc.FetchedAt) < cacheTTL {
				c.oci = oc
				return oc.Prices, nil
			}
		}
	}
	base := c.OCIBase
	if base == "" {
		base = "https://apexapps.oracle.com"
	}
	p, err := c.fetchOCI(ctx, base)
	if err != nil {
		c.ociErr, c.ociErrAt = err, c.now()
		return nil, err
	}
	c.ociErr = nil
	oc := ociCache{c.now(), p}
	if file != "" {
		if b, err := json.Marshal(oc); err == nil && os.MkdirAll(c.CacheDir, 0o755) == nil {
			writeAtomic(file, b)
		}
	}
	c.oci = oc
	return p, nil
}

const ociRetry = 10 * time.Minute

func (c *Client) fetchOCI(ctx context.Context, base string) (map[string]float64, error) {
	resp, err := c.get(ctx, base+"/pls/apex/cetools/api/v1/products/?currencyCode=USD")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return parseOCI(resp.Body)
}

// ociHourly prices one node by its shape: flexible shapes (sized by OCIKey) per OCPU and per GB, fixed shapes per OCPU.
func (c *Client) ociHourly(ctx context.Context, k Key) (float64, string, error) {
	var parts []string
	var qty []float64
	if m := ociSizedRe.FindStringSubmatch(k.Type); m != nil {
		o, _ := strconv.Atoi(m[2])
		g, _ := strconv.Atoi(m[3])
		pn, ok := ociFlex[m[1]]
		if !ok {
			return 0, "", fmt.Errorf("no oci price for shape %s", k.Type)
		}
		parts, qty = pn[:], []float64{float64(o), float64(g)}
	} else if m := ociFixedRe.FindStringSubmatch(k.Type); m != nil {
		o, _ := strconv.Atoi(m[2])
		parts, qty = []string{ociFixed[m[1]]}, []float64{float64(o)}
	} else {
		if _, ok := ociFlex[k.Type]; ok {
			return 0, "", fmt.Errorf("no oci price for %s: its cpu is not a whole number of OCPUs (%d vCPU per OCPU) or memory is unknown", k.Type, ociVCPUPerOCPU)
		}
		return 0, "", fmt.Errorf("no oci price for shape %s (A1, GPU, bare-metal and DenseIO shapes are not priced)", k.Type)
	}
	prices, err := c.ociPrices(ctx)
	if err != nil {
		return 0, "", err
	}
	var sum float64
	for i, pn := range parts {
		p, ok := prices[pn]
		if !ok || qty[i] <= 0 {
			return 0, "", fmt.Errorf("oci price list has no flat price for part %s (%s)", pn, k.Type)
		}
		sum += p * qty[i]
	}
	return math.Round(sum*1e6) / 1e6, "oci on-demand (preemptible capacity not detected)", nil
}
