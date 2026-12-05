package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// Spec 052 (S109): the agent's own idle Cloud NAT check on Google Cloud, once a day, only when the customer turned it on (NAT_CHECK in setup.sh,
// cloud.gcp.natCheck in the chart). Google has no Recommender for Cloud NAT. A public NAT gateway older than 14 days whose sent and received bytes
// summed to 0 over those 14 days is idle. The agent asks Monitoring only for router.googleapis.com/nat/sent_bytes_count and received_bytes_count.
// It sends the router, region and NAT name inside the resource id, the router's age and the number of external IPs. Never an address. Nothing is changed.

const (
	gcNATDays    = 14
	gcNATMetric1 = "router.googleapis.com/nat/sent_bytes_count"
	gcNATMetric2 = "router.googleapis.com/nat/received_bytes_count"
	gcMonURL     = "https://monitoring.googleapis.com/v3"
	gcIdleTime   = 3 * time.Minute
)

// Names are untrusted text from the customer's project: a plain name of at most 64 characters, or the gateway is skipped.
var (
	gcNameRe   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,62}[a-z0-9])?$`)
	gcRegionRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
)

// gcNAT is one NAT gateway of a router, as plain values. Created is the router's creation time: a NAT config has none, and it is never older than its router.
type gcNAT struct {
	Router, RouterID, Region, Name string
	IPs                            int // external IPs set by hand; 0 with automatic allocation (not known)
	Public                         bool
	Created                        time.Time
}

func (n gcNAT) key() string { return n.Region + "/" + n.RouterID + "/" + n.Name }

// gcSeries is what Monitoring answered for one gateway: how many daily points and their sum in bytes.
type gcSeries struct {
	Days int
	Sum  float64
}

type gcNATAPI interface {
	NATs(ctx context.Context) ([]gcNAT, error)
	// NATBytes is the daily sums of one NAT metric over [start, end) for every gateway of the project, keyed by gcNAT.key.
	NATBytes(ctx context.Context, metric string, start, end time.Time) (map[string]gcSeries, error)
}

type gcpIdleChecks struct {
	api     gcNATAPI
	project string
	log     io.Writer
}

func (c gcpIdleChecks) scan(ctx context.Context, now time.Time, _ func() (clusterIDs, error)) *idleReport {
	ctx, cancel := context.WithTimeout(ctx, gcIdleTime)
	defer cancel()
	ns, err := c.api.NATs(ctx)
	if err != nil {
		fmt.Fprintln(c.log, "phrontis agent: Google idle check nat: routers:", codeOf(err)) // the code only: no name
		return nil
	}
	var old []gcNAT
	for _, n := range ns {
		if n.Public && gcNameRe.MatchString(n.Router) && gcNameRe.MatchString(n.Name) && gcRegionRe.MatchString(n.Region) && !n.Created.IsZero() && now.Sub(n.Created) >= gcNATDays*24*time.Hour {
			old = append(old, n)
		}
	}
	rep := &idleReport{Cloud: "gcp", Account: c.project}
	if len(old) == 0 {
		rep.Kinds = []string{"nat"}
		return rep
	}
	start, end := now.Add(-gcNATDays*24*time.Hour), now
	var got [2]map[string]gcSeries
	for i, m := range []string{gcNATMetric1, gcNATMetric2} {
		if got[i], err = c.api.NATBytes(ctx, m, start, end); err != nil { // 403 here: the Settings line comes from the daily test of group "monitoring"
			fmt.Fprintln(c.log, "phrontis agent: Google idle check nat: metrics:", codeOf(err))
			return nil
		}
	}
	whole := true
	for _, n := range old {
		s, r := gcLookup(got[0], n), gcLookup(got[1], n)
		switch {
		case s.Days < gcNATDays || r.Days < gcNATDays:
			whole = false // no data (or a gap) is not 0: neither idle nor busy
		case s.Sum == 0 && r.Sum == 0:
			if len(rep.Findings) < idleMax {
				rep.Findings = append(rep.Findings, idleFinding{Kind: "nat", ID: gcNATID(c.project, n), Region: n.Region, AgeDays: days(now, n.Created), IPs: n.IPs})
			} else {
				whole = false // capped: not read in full
			}
		}
	}
	if whole {
		rep.Kinds = []string{"nat"}
	}
	fmt.Fprintf(c.log, "phrontis agent: Google idle check: %d idle Cloud NAT gateways\n", len(rep.Findings))
	return rep
}

// gcLookup finds a gateway's series. Google's docs call the label router_id only "Identifier of the router": match the router's numeric id or its name.
func gcLookup(m map[string]gcSeries, n gcNAT) gcSeries {
	if s, ok := m[n.key()]; ok {
		return s
	}
	return m[n.Region+"/"+n.Router+"/"+n.Name]
}

// gcNATID is the id of a gateway: projects/<project>/regions/<region>/routers/<router>/nats/<name>. It matches store.gcNATIDRe and web/src/gcplogic.ts.
func gcNATID(project string, n gcNAT) string {
	return "projects/" + project + "/regions/" + n.Region + "/routers/" + n.Router + "/nats/" + n.Name
}

// NATs lists the routers of the project (aggregated, at most gcMaxPages pages) and keeps the NAT gateways. Only these fields are decoded.
func (c *gcpClients) NATs(ctx context.Context) (out []gcNAT, err error) {
	q := url.Values{"returnPartialSuccess": {"true"}}
	for range gcMaxPages {
		var l struct {
			Items map[string]struct {
				Routers []struct {
					ID                string `json:"id"`
					Name              string `json:"name"`
					CreationTimestamp string `json:"creationTimestamp"`
					Nats              []struct {
						Name             string   `json:"name"`
						Type             string   `json:"type"`
						NatIps           []string `json:"natIps"`
						NatIpAllocateOpt string   `json:"natIpAllocateOption"`
					} `json:"nats"`
				} `json:"routers"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.get(ctx, c.computeURL+"/projects/"+c.project+"/aggregated/routers", q, &l); err != nil {
			return nil, err
		}
		for scope, v := range l.Items {
			for _, r := range v.Routers {
				created, _ := time.Parse(time.RFC3339, r.CreationTimestamp)
				for _, n := range r.Nats {
					g := gcNAT{Router: r.Name, RouterID: r.ID, Region: trimScope(scope), Name: n.Name, Public: n.Type == "" || n.Type == "PUBLIC", Created: created}
					if n.NatIpAllocateOpt == "MANUAL_ONLY" {
						g.IPs = len(n.NatIps)
					}
					out = append(out, g)
				}
			}
		}
		if l.NextPageToken == "" {
			return out, nil
		}
		q.Set("pageToken", l.NextPageToken)
	}
	return nil, fmt.Errorf("too many pages")
}

// probeMonitoring is one cheap read of the NAT metric (one series, the last hour), thrown away: it tells the Settings page whether the right is granted.
func (c *gcpClients) probeMonitoring(ctx context.Context, now time.Time) error {
	var sink map[string]any
	return c.get(ctx, c.monURL+"/projects/"+c.project+"/timeSeries", url.Values{
		"filter": {`metric.type="` + gcNATMetric1 + `" AND resource.type="nat_gateway"`}, "pageSize": {"1"}, "view": {"HEADERS"},
		"interval.startTime": {now.Add(-time.Hour).UTC().Format(time.RFC3339)}, "interval.endTime": {now.UTC().Format(time.RFC3339)}}, &sink)
}

// NATBytes reads one metric of all gateways with one list call per page: daily sums (ALIGN_SUM over 86400 s), summed over the protocol, one series per gateway.
// https://docs.cloud.google.com/monitoring/api/ref_v3/rest/v3/projects.timeSeries/list
func (c *gcpClients) NATBytes(ctx context.Context, metric string, start, end time.Time) (map[string]gcSeries, error) {
	q := url.Values{
		"filter":                         {`metric.type="` + metric + `" AND resource.type="nat_gateway"`},
		"interval.startTime":             {start.UTC().Truncate(time.Minute).Format(time.RFC3339)},
		"interval.endTime":               {end.UTC().Truncate(time.Minute).Format(time.RFC3339)},
		"aggregation.alignmentPeriod":    {"86400s"},
		"aggregation.perSeriesAligner":   {"ALIGN_SUM"},
		"aggregation.crossSeriesReducer": {"REDUCE_SUM"},
		"aggregation.groupByFields":      {"resource.label.region", "resource.label.router_id", "resource.label.gateway_name"},
		"view":                           {"FULL"},
	}
	out := map[string]gcSeries{}
	for range gcMaxPages {
		var l struct {
			TimeSeries []struct {
				Resource struct {
					Labels map[string]string `json:"labels"`
				} `json:"resource"`
				Points []struct {
					Value struct {
						Int    string   `json:"int64Value"`
						Double *float64 `json:"doubleValue"`
					} `json:"value"`
				} `json:"points"`
			} `json:"timeSeries"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.get(ctx, c.monURL+"/projects/"+c.project+"/timeSeries", q, &l); err != nil {
			return nil, err
		}
		for _, ts := range l.TimeSeries {
			k := ts.Resource.Labels["region"] + "/" + ts.Resource.Labels["router_id"] + "/" + ts.Resource.Labels["gateway_name"]
			s := out[k]
			for _, p := range ts.Points {
				var n float64
				switch {
				case p.Value.Int != "":
					v, err := strconv.ParseFloat(p.Value.Int, 64)
					if err != nil {
						continue // no parseable value is not a 0-byte day
					}
					n = v
				case p.Value.Double != nil:
					n = *p.Value.Double
				default:
					continue
				}
				s.Sum += n
				s.Days++
			}
			out[k] = s
		}
		if l.NextPageToken == "" {
			return out, nil
		}
		q.Set("pageToken", l.NextPageToken)
	}
	return nil, fmt.Errorf("too many pages")
}
