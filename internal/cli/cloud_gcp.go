package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2/google"

	"github.com/cursopic/phrontis/internal/perms"
)

// Spec 048: the agent reads Google Cloud with the identity the customer gave its Kubernetes service account (Workload Identity Federation for GKE,
// direct principal binding: no annotation, no key; https://docs.cloud.google.com/kubernetes-engine/docs/concepts/workload-identity). The Google client
// libraries take the token from the GKE metadata server by themselves. Like AWS and Azure it sends only the result of a daily test: which read groups
// work and, for a failed one, a short error code. What to call comes from this file, never from the server. One cloud per agent: AWS, then Azure, then Google.

var gcpProjectRe = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

// gcpEnabled: the chart gave the project id (empty = off).
func gcpEnabled(get func(string) string) bool {
	return gcpProjectRe.MatchString(get("PHRONTIS_GCP_PROJECT_ID"))
}

// gcpGroups is every read group, and the optional Cloud NAT one only when the chart turned the check on (spec 052).
func gcpGroups(natCheck bool) (out []string) {
	for _, r := range perms.GCPReads {
		if !r.Optional || natCheck {
			out = append(out, r.Group)
		}
	}
	return out
}

// gcpError is a non-2xx answer of a Google API: the HTTP status and the first reason word of the body. The message is never kept.
type gcpError struct {
	Code   int
	Reason string
}

func (e *gcpError) Error() string { return fmt.Sprintf("Google API answered %d", e.Code) }

// gcpHTTP is the HTTP status of a Google API error, or 0.
func gcpHTTP(err error) int {
	var ge *gcpError
	if errors.As(err, &ge) {
		return ge.Code
	}
	return 0
}

// gcpCode reduces a Google API error to a short code, never its message: "quota" for 429, else the error's reason when it is a plain word,
// else a word for the HTTP status; "" when err is not a Google API error.
func gcpCode(err error) string {
	reason := ""
	var ge *gcpError
	if errors.As(err, &ge) {
		reason = ge.Reason
	}
	switch h := gcpHTTP(err); {
	case h == 429:
		return "quota"
	case reason != "" && awsCode.MatchString(reason):
		return reason
	case h == 401:
		return "Unauthenticated"
	case h == 403:
		return "PermissionDenied"
	case h == 404:
		return "NotFound"
	case h > 0:
		return fmt.Sprintf("HTTP%d", h)
	}
	return ""
}

// newGCPDaily is nil when the chart gave no project.
func newGCPDaily(ctx context.Context, log io.Writer) *awsDaily {
	if !gcpEnabled(os.Getenv) {
		return nil
	}
	c, err := newGCPClients(ctx, os.Getenv("PHRONTIS_GCP_PROJECT_ID"))
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: Google Cloud is off:", codeOf(err))
		return nil
	}
	nat := os.Getenv("PHRONTIS_GCP_NAT_CHECK") == "true"
	d := &awsDaily{label: "Google Cloud", provider: "gcp", api: c, groups: gcpGroups(nat), now: time.Now, log: log}
	if nat {
		d.idle = gcpIdleChecks{api: c, project: c.project, log: log}
	}
	d.advice = gcpAdviceChecks{api: c, project: c.project, log: log, sleep: time.Sleep, mark: d.setCode}
	return d
}

// gcpClients makes the list calls (GET only) over REST with Application Default Credentials: on GKE the token comes from the metadata server and
// is refreshed by the client. The generated clients were tried and dropped for size: cloud.google.com/go/compute adds about 94 MB to the binary and
// google.golang.org/api/compute/v1 about 12 MB; this file adds a few hundred KB. The endpoints and fields are those of the REST references:
// https://docs.cloud.google.com/compute/docs/reference/rest/v1/disks/aggregatedList (and addresses, routers, regions, zones) and
// https://docs.cloud.google.com/recommender/docs/reference/rest/v1/projects.locations.recommenders.recommendations/list.
type gcpClients struct {
	project             string
	hc                  *http.Client
	computeURL, recoURL string
	monURL              string // Cloud Monitoring (spec 052), asked only when the NAT check is on
}

const (
	gcComputeURL = "https://compute.googleapis.com/compute/v1"
	gcRecoURL    = "https://recommender.googleapis.com/v1"
	gcScope      = "https://www.googleapis.com/auth/cloud-platform" // the roles decide what the token can do; compute.readonly would not cover Recommender
)

func newGCPClients(ctx context.Context, project string) (*gcpClients, error) {
	hc, err := google.DefaultClient(ctx, gcScope)
	if err != nil {
		return nil, err
	}
	hc.Timeout = probeTimeout
	return &gcpClients{project: project, hc: hc, computeURL: gcComputeURL, recoURL: gcRecoURL, monURL: gcMonURL}, nil
}

// get reads one JSON answer. A non-2xx answer becomes a *gcpError (code and reason; the message is never used).
func (c *gcpClients) get(ctx context.Context, u string, q url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Errors  []struct{ Reason string }
				Details []struct{ Reason string }
			}
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		ge := &gcpError{Code: resp.StatusCode}
		for _, r := range append(e.Error.Errors, e.Error.Details...) { // "rateLimitExceeded" or "RATE_LIMIT_EXCEEDED"
			if r.Reason != "" {
				ge.Reason = r.Reason
				break
			}
		}
		return ge
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// Probe is one cheap read per group: the first page of one item, thrown away. The Recommender group costs one read of the shared daily quota.
func (c *gcpClients) Probe(ctx context.Context, group string) (err error) {
	one := url.Values{"maxResults": {"1"}}
	var sink map[string]json.RawMessage
	switch group {
	case "recommender":
		_, _, _, err = c.Recs(ctx, "global", gcImageIdle.id, 1, 1)
	case "disks":
		err = c.get(ctx, c.computeURL+"/projects/"+c.project+"/aggregated/disks", one, &sink)
	case "addresses":
		err = c.get(ctx, c.computeURL+"/projects/"+c.project+"/aggregated/addresses", one, &sink)
	case "routers":
		err = c.get(ctx, c.computeURL+"/projects/"+c.project+"/aggregated/routers", one, &sink)
	case "monitoring":
		err = c.probeMonitoring(ctx, time.Now())
	case "regions":
		err = c.get(ctx, c.computeURL+"/projects/"+c.project+"/regions", one, &sink)
	case "zones":
		err = c.get(ctx, c.computeURL+"/projects/"+c.project+"/zones", one, &sink)
	default:
		err = errors.New("unknown group")
	}
	return err
}

const gcMaxPages = 50 // a safety stop on the aggregated lists: a project has about 150 zone and region scopes, a page holds 500

// scopeList is the part of an aggregated answer that is read: which scopes hold a disk or an address. Nothing else is decoded, so no name, label or
// description is ever held.
type scopeList struct {
	Items map[string]struct {
		Disks     []json.RawMessage `json:"disks"`
		Addresses []json.RawMessage `json:"addresses"`
	} `json:"items"`
	NextPageToken string `json:"nextPageToken"`
}

// scopesOf lists the scope names ("zones/us-central1-a", "regions/us-central1", "global") of an aggregated list that hold something.
func (c *gcpClients) scopesOf(ctx context.Context, kind string) (out []string, err error) {
	q := url.Values{"returnPartialSuccess": {"true"}}
	for range gcMaxPages {
		var l scopeList
		if err := c.get(ctx, c.computeURL+"/projects/"+c.project+"/aggregated/"+kind, q, &l); err != nil {
			return nil, err
		}
		for k, v := range l.Items {
			if len(v.Disks)+len(v.Addresses) > 0 {
				out = append(out, k)
			}
		}
		if l.NextPageToken == "" {
			return out, nil
		}
		q.Set("pageToken", l.NextPageToken)
	}
	return nil, errors.New("too many pages")
}

// Locations reads where this project has disks and reserved addresses (scope names only), to know which Recommender locations are worth a read.
func (c *gcpClients) Locations(ctx context.Context) (disks, addrs []string, err error) {
	if disks, err = c.scopesOf(ctx, "disks"); err != nil {
		return nil, nil, err
	}
	if addrs, err = c.scopesOf(ctx, "addresses"); err != nil {
		return nil, nil, err
	}
	return disks, addrs, nil
}

func trimScope(k string) string { return k[strings.LastIndex(k, "/")+1:] }

type gcMoney struct {
	CurrencyCode string `json:"currencyCode"`
	Units        string `json:"units"` // an int64 as a string in JSON
	Nanos        int32  `json:"nanos"`
}

type recList struct {
	Recommendations []struct {
		TargetResources []string `json:"targetResources"`
		PrimaryImpact   struct {
			CostProjection struct {
				Cost                gcMoney `json:"cost"`
				CostInLocalCurrency gcMoney `json:"costInLocalCurrency"`
				Duration            string  `json:"duration"`
			} `json:"costProjection"`
		} `json:"primaryImpact"`
	} `json:"recommendations"`
	NextPageToken string `json:"nextPageToken"`
}

func (m gcMoney) units() int64 {
	n, _ := strconv.ParseInt(m.Units, 10, 64)
	return n
}

// Recs reads the active recommendations of one recommender in one location, at most maxPages pages (one read of the quota each). Only the target
// resource names and the cost projection are decoded: not the description, the overview or the operations.
func (c *gcpClients) Recs(ctx context.Context, location, rid string, pageSize, maxPages int) (all []gcRec, reads int, more bool, err error) {
	u := c.recoURL + "/projects/" + c.project + "/locations/" + location + "/recommenders/" + rid + "/recommendations"
	q := url.Values{"filter": {"stateInfo.state = ACTIVE"}, "pageSize": {strconv.Itoa(pageSize)}}
	for reads < maxPages {
		var out recList
		err := c.get(ctx, u, q, &out)
		reads++
		if err != nil {
			return nil, reads, false, err
		}
		for _, r := range out.Recommendations {
			p := r.PrimaryImpact.CostProjection
			all = append(all, gcRec{Targets: r.TargetResources, Cur: p.Cost.CurrencyCode, Units: p.Cost.units(), Nanos: p.Cost.Nanos,
				LCur: p.CostInLocalCurrency.CurrencyCode, LUnits: p.CostInLocalCurrency.units(), LNanos: p.CostInLocalCurrency.Nanos, Secs: gcSeconds(p.Duration)})
		}
		if out.NextPageToken == "" {
			return all, reads, false, nil
		}
		q.Set("pageToken", out.NextPageToken)
	}
	return all, reads, true, nil
}

// gcSeconds reads a protobuf duration in JSON form ("2592000s"); 0 when it is anything else.
func gcSeconds(d string) int64 {
	n, err := strconv.ParseInt(strings.TrimSuffix(d, "s"), 10, 64)
	if err != nil || !strings.HasSuffix(d, "s") {
		return 0
	}
	return n
}
