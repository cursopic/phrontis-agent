// Package pricing looks up public on-demand and spot list prices (USD per instance-hour)
// from the AWS Price List bulk files and the Azure Retail Prices API.
package pricing

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Key identifies a node's price. Windows nodes have no Key: those prices are not built.
type Key struct {
	Provider, Region, Type string
	Spot                   bool
}

func first(l map[string]string, keys ...string) string {
	for _, k := range keys {
		if v := l[k]; v != "" {
			return v
		}
	}
	return ""
}

// KeyOf reads a node's provider ID and labels; false means the node cannot be priced.
func KeyOf(providerID string, labels map[string]string) (Key, bool) {
	var k Key
	switch {
	case strings.HasPrefix(providerID, "aws://"):
		k.Provider = "aws"
	case strings.HasPrefix(providerID, "azure://"):
		k.Provider = "azure"
	case strings.HasPrefix(providerID, "gce://"):
		k.Provider = "gcp"
	case strings.HasPrefix(providerID, "oci://"), strings.HasPrefix(providerID, "ocid1.instance."): // the OKE cloud controller sets either form
		k.Provider = "oci"
	default:
		return k, false
	}
	k.Type = first(labels, "node.kubernetes.io/instance-type", "beta.kubernetes.io/instance-type")
	k.Region = first(labels, "topology.kubernetes.io/region", "failure-domain.beta.kubernetes.io/region")
	if os, ok := labels["kubernetes.io/os"]; k.Type == "" || k.Region == "" || (ok && os != "linux") {
		return Key{}, false
	}
	k.Spot = labels["karpenter.sh/capacity-type"] == "spot" || labels["eks.amazonaws.com/capacityType"] == "SPOT" ||
		labels["cloud.google.com/gke-spot"] == "true" || labels["cloud.google.com/gke-preemptible"] == "true" || labels["kubernetes.azure.com/scalesetpriority"] == "spot"
	return k, true
}

// Client fetches prices. Zero fields take defaults; it is safe for concurrent use (one lock, so a cold region downloads once).
type Client struct {
	HTTP               *http.Client
	CacheDir           string // empty: no disk cache
	Now                func() time.Time
	AWSBase, AzureBase string
	OCIBase            string
	GCPBase            string     // empty: cloudbilling.googleapis.com
	GCPKey             string     // Cloud Billing API key from PHRONTIS_GCP_API_KEY; empty: GCP nodes stay unpriced. Sent as a header, never logged.
	gcpMu              sync.Mutex // held across the download, like mu
	gcp                gcpCache
	gcpErr             error // last failed fetch, kept for gcpRetry
	gcpErrAt           time.Time
	AWSFeedBase        string     // S100 region comparison feed; empty: the vendor's host
	regMu              sync.Mutex // held across a download, like mu
	reg                map[string]regionCache
	az                 map[Key]azureRegionCache
	ociMu              sync.Mutex // held across the download, like mu
	oci                ociCache
	ociErr             error // last failed fetch, kept for ociRetry
	ociErrAt           time.Time
	mu                 sync.Mutex          // guards aws and elb; held across a download so concurrent callers wait for it instead of repeating it
	aws                map[string]awsCache // region -> prices, so one run downloads a region once
	elb                map[string]map[string]float64
	dto                map[string]float64 // region -> USD per GB out to the internet
	eip                map[string]float64 // region -> USD per hour of an idle public IPv4 address (S91)
	Spot               SpotAPI            // nil: spot nodes are priced as on-demand (the CLI has no AWS key)
	spotMu             sync.Mutex
	spot               map[string]spotCache // region/type -> last lookup
}

const cacheTTL = 24 * time.Hour

// The AWS file takes seconds on a good link; the timeout only stops a stalled download from hanging the CLI.
var defaultHTTP = &http.Client{Timeout: 5 * time.Minute}

var (
	regionRe = regexp.MustCompile(`^[a-z0-9-]+$`)
	typeRe   = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) get(ctx context.Context, u string) (*http.Response, error) {
	h := c.HTTP
	if h == nil {
		h = defaultHTTP
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return resp, nil
}

// Hourly returns the whole-instance price per hour in USD and where it came from.
func (c *Client) Hourly(ctx context.Context, k Key) (float64, string, error) {
	if !regionRe.MatchString(k.Region) || !typeRe.MatchString(k.Type) {
		return 0, "", fmt.Errorf("refusing odd region %q or type %q", k.Region, k.Type)
	}
	switch k.Provider {
	case "aws":
		d, err := c.awsRegion(ctx, k.Region)
		if err != nil {
			return 0, "", err
		}
		p, ok := d.Prices[k.Type]
		if !ok {
			return 0, "", fmt.Errorf("no on-demand Linux price for %s in %s", k.Type, k.Region)
		}
		if k.Spot && c.Spot != nil {
			s := c.SpotHourly(ctx, k)
			if s.Reason == "" {
				return s.Hourly, "aws " + s.Label(), nil
			}
			return p, "aws spot (priced as on-demand: " + s.Reason + ")", nil
		}
		if k.Spot {
			return p, "aws spot (priced as on-demand: AWS has no public spot price list)", nil
		}
		return p, "aws on-demand", nil
	case "azure":
		return c.azure(ctx, k)
	case "oci":
		return c.ociHourly(ctx, k)
	case "gcp":
		return c.gcpHourly(ctx, k)
	}
	return 0, "", fmt.Errorf("unknown provider %q", k.Provider)
}
