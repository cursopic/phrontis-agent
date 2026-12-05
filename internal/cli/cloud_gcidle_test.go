package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var gcNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

type fakeNAT struct {
	nats  []gcNAT
	bytes map[string]map[string]gcSeries // metric -> key -> series
	err   error
	calls []string
}

func (f *fakeNAT) NATs(context.Context) ([]gcNAT, error) { return f.nats, nil }
func (f *fakeNAT) NATBytes(_ context.Context, m string, _, _ time.Time) (map[string]gcSeries, error) {
	f.calls = append(f.calls, m)
	return f.bytes[m], f.err
}

func natOf(name string, ageDays int) gcNAT {
	return gcNAT{Router: "rt-1", RouterID: "123", Region: "europe-west1", Name: name, IPs: 2, Public: true, Created: gcNow.Add(-time.Duration(ageDays) * 24 * time.Hour)}
}

func both(f *fakeNAT, n gcNAT, days int, sent, recv float64) {
	f.bytes = map[string]map[string]gcSeries{gcNATMetric1: {}, gcNATMetric2: {}}
	f.bytes[gcNATMetric1][n.key()] = gcSeries{days, sent}
	f.bytes[gcNATMetric2][n.key()] = gcSeries{days, recv}
}

func scanNAT(f *fakeNAT) *idleReport {
	return gcpIdleChecks{api: f, project: gcProj, log: io.Discard}.scan(context.Background(), gcNow, nil)
}

func TestGCPIdleNAT(t *testing.T) {
	n := natOf("nat-1", 40)
	// 0 bytes both ways for 14 days: a finding, with its id, region, age and IP count
	f := &fakeNAT{nats: []gcNAT{n}}
	both(f, n, 14, 0, 0)
	rep := scanNAT(f)
	want := "projects/" + gcProj + "/regions/europe-west1/routers/rt-1/nats/nat-1"
	if rep == nil || rep.Cloud != "gcp" || rep.Account != gcProj || len(rep.Kinds) != 1 || len(rep.Findings) != 1 ||
		rep.Findings[0] != (idleFinding{Kind: "nat", ID: want, Region: "europe-west1", AgeDays: 40, IPs: 2}) {
		t.Fatalf("report %+v", rep)
	}
	if len(f.calls) != 2 { // only the two NAT series are asked for
		t.Errorf("metrics asked: %v", f.calls)
	}
	// traffic in either direction: no finding, the kind is still read in full
	for _, c := range [][2]float64{{1, 0}, {0, 5}} {
		both(f, n, 14, c[0], c[1])
		if rep = scanNAT(f); len(rep.Findings) != 0 || len(rep.Kinds) != 1 {
			t.Errorf("traffic %v: %+v", c, rep)
		}
	}
	// no data is not 0: no finding, and the kind is not "read in full" so an old finding is kept
	f.bytes = map[string]map[string]gcSeries{gcNATMetric1: {}, gcNATMetric2: {}}
	if rep = scanNAT(f); len(rep.Findings) != 0 || len(rep.Kinds) != 0 {
		t.Errorf("no data: %+v", rep)
	}
	both(f, n, 9, 0, 0) // a gap: fewer than 14 days of points
	if rep = scanNAT(f); len(rep.Findings) != 0 || len(rep.Kinds) != 0 {
		t.Errorf("gap: %+v", rep)
	}
	// 403 on Monitoring: no report at all, and no name in the log
	f.err = &gcpError{Code: 403, Reason: "IAM_PERMISSION_DENIED"}
	if scanNAT(f) != nil {
		t.Error("a 403 must give no report")
	}
}

func TestGCPIdleNATFilters(t *testing.T) {
	young := natOf("nat-young", 13)
	private := natOf("nat-priv", 40)
	private.Public = false
	bad := natOf("Bad Name;x", 40)
	long := natOf(strings.Repeat("a", 65), 40)
	noTime := natOf("nat-notime", 40)
	noTime.Created = time.Time{}
	f := &fakeNAT{nats: []gcNAT{young, private, bad, long, noTime}}
	rep := scanNAT(f)
	if rep == nil || len(rep.Findings) != 0 || len(f.calls) != 0 {
		t.Errorf("report %+v, calls %v", rep, f.calls)
	}
	// exactly 14 days old counts
	n := natOf("nat-edge", 14)
	f = &fakeNAT{nats: []gcNAT{n}}
	both(f, n, 14, 0, 0)
	if rep = scanNAT(f); len(rep.Findings) != 1 {
		t.Errorf("14 days old: %+v", rep)
	}
}

func TestGCPNATRest(t *testing.T) {
	var q []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = append(q, r.URL.Path+"?"+r.URL.Query().Encode())
		switch {
		case strings.HasSuffix(r.URL.Path, "/aggregated/routers"):
			io.WriteString(w, `{"items":{"regions/europe-west1":{"routers":[{"id":"123","name":"rt-1","creationTimestamp":"2026-10-01T10:00:00.000-07:00","description":"secret","nats":[
				{"name":"nat-a","natIpAllocateOption":"MANUAL_ONLY","natIps":["x","y"]},{"name":"nat-b","type":"PRIVATE"},{"name":"nat-c","natIpAllocateOption":"AUTO_ONLY"}]}]},"regions/x":{"warning":{}}}}`)
		case strings.HasSuffix(r.URL.Path, "/timeSeries") && r.URL.Query().Get("pageSize") == "1":
			w.WriteHeader(403)
			io.WriteString(w, `{"error":{"code":403,"message":"nope `+gcProj+`","errors":[{"reason":"forbidden"}]}}`)
		case strings.HasSuffix(r.URL.Path, "/timeSeries"):
			pts := strings.Repeat(`{"value":{"int64Value":"0"}},`, 13) + `{"value":{"int64Value":"0"}}`
			io.WriteString(w, `{"timeSeries":[{"resource":{"labels":{"region":"europe-west1","router_id":"123","gateway_name":"nat-a"}},"points":[`+pts+`]},
				{"resource":{"labels":{"region":"europe-west1","router_id":"123","gateway_name":"nat-c"}},"points":[{"value":{"int64Value":"42"}}]}]}`)
		}
	}))
	defer srv.Close()
	c := &gcpClients{project: gcProj, hc: srv.Client(), computeURL: srv.URL + "/compute/v1", monURL: srv.URL + "/v3"}
	ns, err := c.NATs(context.Background())
	if err != nil || len(ns) != 3 || ns[0].Name != "nat-a" || ns[0].IPs != 2 || !ns[0].Public || ns[1].Public || ns[2].IPs != 0 || ns[0].Region != "europe-west1" || ns[0].RouterID != "123" || ns[0].Created.IsZero() {
		t.Fatalf("nats %+v %v", ns, err)
	}
	m, err := c.NATBytes(context.Background(), gcNATMetric1, gcNow.Add(-14*24*time.Hour), gcNow)
	if err != nil || m[ns[0].key()] != (gcSeries{14, 0}) || m[ns[2].key()] != (gcSeries{1, 42}) {
		t.Errorf("bytes %+v %v", m, err)
	}
	last := q[len(q)-1]
	for _, w := range []string{"metric.type%3D%22router.googleapis.com%2Fnat%2Fsent_bytes_count%22", "ALIGN_SUM", "86400s"} {
		if !strings.Contains(last, w) {
			t.Errorf("query lacks %s: %s", w, last)
		}
	}
	err = c.Probe(context.Background(), "monitoring")
	if gcpHTTP(err) != 403 || strings.Contains(codeOf(err), gcProj) || codeOf(err) != "forbidden" {
		t.Errorf("probe: %v %q", err, codeOf(err))
	}
}

// The NAT group is in the daily test only when the chart turned the check on; the payload has no free text.
func TestGCPNATGroupAndPayload(t *testing.T) {
	if len(gcpGroups(false)) != 6 || len(gcpGroups(true)) != 7 || gcpGroups(true)[6] != "monitoring" {
		t.Errorf("groups %v %v", gcpGroups(false), gcpGroups(true))
	}
	d := &awsDaily{api: fakeGCProbe{"monitoring": errors.New("x")}, groups: gcpGroups(true), provider: "gcp", now: time.Now, log: io.Discard, armed: true}
	st := d.take(context.Background())
	if st.Groups[6].Group != "monitoring" || st.Groups[6].Code != "Error" {
		t.Errorf("status %+v", st)
	}
	n := natOf("nat-1", 20)
	f := &fakeNAT{nats: []gcNAT{n}}
	both(f, n, 14, 0, 0)
	b, _ := json.Marshal(scanNAT(f))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for k := range m["Findings"].([]any)[0].(map[string]any) {
		if k != "Kind" && k != "ID" && k != "Region" && k != "AgeDays" && k != "IPs" {
			t.Errorf("unexpected field %s", k)
		}
	}
}

// The series label router_id may be the router's id or its name: both match. A point with no parseable value is not a 0-byte day. A capped scan is not "read in full".
func TestGCPIdleNATLabelsAndCaps(t *testing.T) {
	n := natOf("nat-1", 40)
	for _, key := range []string{n.Region + "/" + n.RouterID + "/" + n.Name, n.Region + "/" + n.Router + "/" + n.Name} {
		f := &fakeNAT{nats: []gcNAT{n}, bytes: map[string]map[string]gcSeries{gcNATMetric1: {key: {14, 0}}, gcNATMetric2: {key: {14, 0}}}}
		if rep := scanNAT(f); len(rep.Findings) != 1 {
			t.Errorf("label %s: %+v", key, rep)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"timeSeries":[{"resource":{"labels":{"region":"r","router_id":"1","gateway_name":"n"}},"points":[{"value":{"int64Value":"0"}},{"value":{}},{"value":{"int64Value":"x"}},{"value":{"doubleValue":0}}]}]}`)
	}))
	defer srv.Close()
	c := &gcpClients{project: gcProj, hc: srv.Client(), monURL: srv.URL}
	m, err := c.NATBytes(context.Background(), gcNATMetric1, gcNow.Add(-14*24*time.Hour), gcNow)
	if err != nil || m["r/1/n"] != (gcSeries{2, 0}) {
		t.Errorf("points %+v %v", m, err)
	}
	f := &fakeNAT{bytes: map[string]map[string]gcSeries{gcNATMetric1: {}, gcNATMetric2: {}}}
	for i := range idleMax + 1 {
		g := natOf("nat-"+strings.Repeat("a", i/26)+string(rune('a'+i%26)), 40)
		f.nats = append(f.nats, g)
		f.bytes[gcNATMetric1][g.key()], f.bytes[gcNATMetric2][g.key()] = gcSeries{14, 0}, gcSeries{14, 0}
	}
	if rep := scanNAT(f); len(rep.Findings) != idleMax || len(rep.Kinds) != 0 {
		t.Errorf("capped: %d findings, kinds %v", len(rep.Findings), rep.Kinds)
	}
}
