package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const gcProj = "my-project-123"

func gcName(kind, loc, name string) string {
	return "//compute.googleapis.com/projects/" + gcProj + "/" + kind + "/" + loc + "/" + name
}

func usd(units int64, secs int64) gcRec { // a cost projection: negative units are a saving
	return gcRec{Cur: "USD", Units: units, Secs: secs}
}

func TestGCPEnabled(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	if !gcpEnabled(env(gcProj)) {
		t.Error("a project id must enable it")
	}
	for _, bad := range []string{"", "My-Project", "a", "has space", "ends-with-", "123-starts-with-digit", "x;rm"} {
		if gcpEnabled(env(bad)) {
			t.Errorf("%q enabled it", bad)
		}
	}
}

type fakeGCProbe map[string]error

func (f fakeGCProbe) Probe(_ context.Context, g string) error { return f[g] }

// The test sends codes only: never the message, which holds the project and resource names.
func TestGCPStatusCodesOnly(t *testing.T) {
	msg := "Permission denied on //compute.googleapis.com/projects/" + gcProj
	f := fakeGCProbe{"recommender": &gcpError{Code: 429, Reason: "rateLimitExceeded"}, "disks": &gcpError{Code: 403, Reason: "IAM_PERMISSION_DENIED"},
		"addresses": &gcpError{Code: 403, Reason: "has a space and " + gcProj}, "routers": errors.New(msg), "regions": context.DeadlineExceeded,
		"zones": &gcpError{Code: 404}}
	d := &awsDaily{api: f, groups: gcpGroups(false), provider: "gcp", now: time.Now, log: io.Discard, armed: true}
	st := d.take(context.Background())
	if st.Provider != "gcp" {
		t.Errorf("provider %q, want gcp", st.Provider)
	}
	got := map[string]string{}
	for _, g := range st.Groups {
		got[g.Group] = g.Code
	}
	want := map[string]string{"recommender": "quota", "disks": "IAM_PERMISSION_DENIED", "addresses": "PermissionDenied", "routers": "Error", "regions": "Timeout", "zones": "NotFound"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if b, _ := json.Marshal(st); strings.Contains(string(b), gcProj) || len(st.Groups) != 6 {
		t.Errorf("status %s", b)
	}
}

// The Azure status now carries its own provider name (it said "aws" before, and the server refused it).
func TestAzureStatusProvider(t *testing.T) {
	d := &awsDaily{api: fakeGCProbe{}, groups: azureGroups(), provider: "azure", now: time.Now, log: io.Discard, armed: true}
	if st := d.take(context.Background()); st.Provider != "azure" {
		t.Errorf("provider %q", st.Provider)
	}
}

func TestGCPSaving(t *testing.T) {
	cases := []struct {
		r    gcRec
		want float64
		ok   bool
	}{
		{usd(-30, 2592000), 30, true},
		{usd(-30, 86400), 900, true}, // a daily figure becomes a 30-day one
		{gcRec{Cur: "USD", Units: -12, Nanos: -500000000, Secs: 2592000}, 12.5, true},
		{usd(5, 2592000), 0, true}, // an increase is no saving
		{usd(-30, 0), 0, false},    // no duration
		{gcRec{Cur: "EUR", Units: -30, Secs: 2592000}, 0, false},
		{gcRec{Cur: "EUR", Units: -30, LCur: "USD", LUnits: -33, Secs: 2592000}, 33, true}, // the local-currency figure only when it is USD
		{gcRec{Secs: 2592000}, 0, false},
	}
	for i, c := range cases {
		if got, ok := gcSaving(c.r); got != c.want || ok != c.ok {
			t.Errorf("case %d: %v %v, want %v %v", i, got, ok, c.want, c.ok)
		}
	}
}

func TestGCConvert(t *testing.T) {
	vm, disk, ip, img := gcName("zones", "us-central1-a", "vm-1"), gcName("zones", "us-central1-a", "disk-1"), gcName("regions", "us-central1", "ip-1"), gcName("global", "images", "img-1")
	own := clusterIDs{Instances: map[string]bool{vm: true}, Volumes: map[string]bool{disk: true}}
	seen := map[string]bool{}
	step := func(loc string, s gcSpec) gcStep { return gcStep{loc, s} }

	it := gcConvert([]gcRec{{Targets: []string{vm}, Cur: "USD", Units: -20, Secs: 2592000}}, step("us-central1-a", gcInstanceIdle), gcProj, own, seen)
	if len(it) != 1 || it[0].Action != "Stop" || it[0].Type != "GceVm" || it[0].Saving != 20 || !it[0].Own || it[0].Region != "us-central1-a" || it[0].ID != vm {
		t.Errorf("idle VM: %+v", it)
	}
	// the same VM from the machine-type recommender is not a second row
	if it = gcConvert([]gcRec{usdWith(vm, -9)}, step("us-central1-a", gcMachineType), gcProj, own, seen); len(it) != 0 {
		t.Errorf("duplicate id kept: %+v", it)
	}
	it = gcConvert([]gcRec{usdWith(disk, -4)}, step("us-central1-a", gcDiskIdle), gcProj, own, seen)
	if len(it) != 1 || it[0].Action != "Delete" || it[0].Type != "GceDisk" || !it[0].Own {
		t.Errorf("idle disk: %+v", it)
	}
	it = gcConvert([]gcRec{usdWith(ip, -7), usdWith(img, -1)}, step("us-central1", gcAddressIdle), gcProj, clusterIDs{}, seen)
	if len(it) != 2 || it[0].Type != "GceAddress" || it[0].Own {
		t.Errorf("idle address: %+v", it)
	}
	// machine type: a saving is Reduce, an increase is Review with no amount
	m1, m2 := gcName("zones", "us-central1-b", "m-1"), gcName("zones", "us-central1-b", "m-2")
	it = gcConvert([]gcRec{usdWith(m1, -8), usdWith(m2, 6)}, step("us-central1-b", gcMachineType), gcProj, clusterIDs{}, seen)
	if len(it) != 2 || it[0].Action != "Reduce" || it[0].Saving != 8 || it[1].Action != "Review" || it[1].Saving != 0 {
		t.Errorf("machine type: %+v", it)
	}
	// Cloud SQL is shown, with its estimate
	sql := "//sqladmin.googleapis.com/projects/" + gcProj + "/instances/db-1"
	it = gcConvert([]gcRec{usdWith(sql, -50)}, step("us-central1", gcSQLIdle), gcProj, clusterIDs{}, seen)
	if len(it) != 1 || it[0].Action != "Review" || it[0].Type != "CloudSql" || it[0].Saving != 50 {
		t.Errorf("cloud sql: %+v", it)
	}
	// a commitment is one row for the project, with no amount, however many regions advise it
	c1 := gcConvert([]gcRec{{Targets: []string{"x"}, Cur: "USD", Units: -99, Secs: 2592000}}, step("us-central1", gcCommitment), gcProj, clusterIDs{}, seen)
	c2 := gcConvert([]gcRec{{}}, step("europe-west1", gcCommitment), gcProj, clusterIDs{}, seen)
	if len(c1) != 1 || c1[0].Action != "Commit" || c1[0].Saving != 0 || c1[0].Region != "global" || c1[0].ID != "//cloudresourcemanager.googleapis.com/projects/"+gcProj || len(c2) != 0 {
		t.Errorf("commitment: %+v %+v", c1, c2)
	}
	// dropped: a name of another project, a name that is not a resource name, no USD figure, a Stop with no saving
	for _, r := range []gcRec{
		usdWith("//compute.googleapis.com/projects/other-project-9/zones/z/instances/a", -5),
		usdWith("//compute.googleapis.com/projects/"+gcProj+"/zones/z/instances/A;drop table", -5),
		usdWith("https://compute.googleapis.com/projects/"+gcProj+"/zones/z/instances/a", -5),
		{Targets: []string{gcName("zones", "z-a", "e1")}, Cur: "EUR", Units: -5, Secs: 2592000},
		usdWith(gcName("zones", "z-a", "e2"), 3),
		{Targets: nil, Cur: "USD", Units: -5, Secs: 2592000},
	} {
		if it = gcConvert([]gcRec{r}, step("z-a", gcInstanceIdle), gcProj, clusterIDs{}, map[string]bool{}); len(it) != 0 {
			t.Errorf("kept %+v: %+v", r, it)
		}
	}
}

func usdWith(target string, units int64) gcRec {
	return gcRec{Targets: []string{target}, Cur: "USD", Units: units, Secs: 2592000}
}

// Only the plain fields leave the cluster.
func TestGCPPayloadHasNoFreeText(t *testing.T) {
	vm := gcName("zones", "us-central1-a", "vm-1")
	it := gcConvert([]gcRec{usdWith(vm, -20)}, gcStep{"us-central1-a", gcInstanceIdle}, gcProj, clusterIDs{}, map[string]bool{})
	b, _ := json.Marshal(adviceReport{Cloud: "gcp", Account: gcProj, Complete: true, Items: it})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	item := m["Items"].([]any)[0].(map[string]any)
	for k := range item {
		if !slices.Contains([]string{"Action", "Type", "ID", "Region", "Saving"}, k) {
			t.Errorf("unexpected field %s", k)
		}
	}
	if m["Cloud"] != "gcp" || m["Account"] != gcProj {
		t.Errorf("report %s", b)
	}
}

type fakeGCP struct {
	disks, addrs []string
	locErr       error
	byKey        map[string]fakeRecs // location + " " + recommender
	calls        []string
}

type fakeRecs struct {
	recs  []gcRec
	pages int // reads this call costs (0 = 1)
	more  bool
	err   error
}

func (f *fakeGCP) Locations(context.Context) ([]string, []string, error) {
	return f.disks, f.addrs, f.locErr
}
func (f *fakeGCP) Recs(_ context.Context, loc, rid string, _, maxPages int) ([]gcRec, int, bool, error) {
	f.calls = append(f.calls, loc+" "+rid)
	r := f.byKey[loc+" "+rid]
	n := max(r.pages, 1)
	return r.recs, min(n, maxPages), r.more, r.err
}

func newChecks(api gcpAPI) (gcpAdviceChecks, *[]time.Duration, *[]string) {
	var slept []time.Duration
	var marks []string
	return gcpAdviceChecks{api: api, project: gcProj, log: io.Discard, sleep: func(d time.Duration) { slept = append(slept, d) },
		mark: func(g, c string) { marks = append(marks, g+"="+c) }}, &slept, &marks
}

func noOwn() (clusterIDs, error) { return clusterIDs{}, nil }

// Only locations that hold resources are read: two zones and their region, a second region with an address, plus global.
func TestGCPScanReadsOnlyLocationsWithResources(t *testing.T) {
	vm := gcName("zones", "us-central1-a", "vm-1")
	f := &fakeGCP{disks: []string{"zones/us-central1-a", "zones/us-central1-b", "bad scope;"}, addrs: []string{"regions/europe-west1", "global"},
		byKey: map[string]fakeRecs{"us-central1-a " + gcInstanceIdle.id: {recs: []gcRec{usdWith(vm, -20)}}}}
	c, _, marks := newChecks(f)
	rep := c.scan(context.Background(), noOwn)
	if rep == nil || !rep.Complete || rep.Cloud != "gcp" || rep.Account != gcProj || len(rep.Items) != 1 || len(*marks) != 0 {
		t.Fatalf("report %+v marks %v", rep, *marks)
	}
	want := 2 + 4*2 + 3*2 // global: image, address; two regions: 4 each; two zones: 3 each
	if len(f.calls) != want {
		t.Errorf("%d reads, want %d: %v", len(f.calls), want, f.calls)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "bad") || strings.Contains(call, "europe-west1 google.compute.instance") {
			t.Errorf("read of a place without resources: %s", call)
		}
	}
	// a node of this cluster in a zone with no disk listed still gets its zone read
	f2 := &fakeGCP{byKey: map[string]fakeRecs{}}
	c2, _, _ := newChecks(f2)
	c2.scan(context.Background(), func() (clusterIDs, error) {
		return clusterIDs{Instances: map[string]bool{gcName("zones", "asia-east1-b", "n1"): true}}, nil
	})
	if !slices.Contains(f2.calls, "asia-east1-b "+gcInstanceIdle.id) || !slices.Contains(f2.calls, "asia-east1 "+gcCommitment.id) {
		t.Errorf("own node zone not read: %v", f2.calls)
	}
}

// 429: wait and retry; when it keeps coming, stop, say "quota" and keep the report incomplete so nothing stored is forgotten.
func TestGCPScanQuotaBackoff(t *testing.T) {
	f := &fakeGCP{disks: []string{"zones/us-central1-a"}, byKey: map[string]fakeRecs{"global " + gcImageIdle.id: {err: &gcpError{Code: 429, Reason: "RATE_LIMIT_EXCEEDED"}}}}
	c, slept, marks := newChecks(f)
	rep := c.scan(context.Background(), noOwn)
	if rep == nil || rep.Complete || len(rep.Items) != 0 {
		t.Fatalf("report %+v", rep)
	}
	if !slices.Equal(*slept, gcBackoff) {
		t.Errorf("waited %v, want %v", *slept, gcBackoff)
	}
	if !slices.Equal(*marks, []string{"recommender=quota"}) {
		t.Errorf("marks %v", *marks)
	}
	if len(f.calls) != len(gcBackoff)+1 {
		t.Errorf("%d calls after a 429, want %d then stop: %v", len(f.calls), len(gcBackoff)+1, f.calls)
	}
}

// A 429 that goes away after one wait is not a failure.
func TestGCPScanRetryRecovers(t *testing.T) {
	n := 0
	api := &flaky{fn: func() ([]gcRec, error) {
		if n++; n == 1 {
			return nil, &gcpError{Code: 429}
		}
		return nil, nil
	}}
	c, slept, marks := newChecks(api)
	rep := c.scan(context.Background(), noOwn)
	if rep == nil || !rep.Complete || len(*slept) != 1 || len(*marks) != 0 {
		t.Errorf("report %+v slept %v marks %v", rep, *slept, *marks)
	}
}

type flaky struct{ fn func() ([]gcRec, error) }

func (flaky) Locations(context.Context) ([]string, []string, error) { return nil, nil, nil }
func (f *flaky) Recs(context.Context, string, string, int, int) ([]gcRec, int, bool, error) {
	r, err := f.fn()
	return r, 1, false, err
}

// The reads of a pass are capped, and a cut pass is not complete.
func TestGCPScanReadCap(t *testing.T) {
	var zones []string
	for i := range 30 {
		zones = append(zones, "zones/zone-"+string(rune('a'+i%26))+string(rune('a'+i/26))+"-a")
	}
	f := &fakeGCP{disks: zones, byKey: map[string]fakeRecs{}}
	c, _, _ := newChecks(f)
	rep := c.scan(context.Background(), noOwn)
	if rep == nil || rep.Complete {
		t.Fatalf("a cut pass must not be complete: %+v", rep)
	}
	if len(f.calls) != gcMaxReads {
		t.Errorf("%d reads, want the cap %d", len(f.calls), gcMaxReads)
	}
}

// One recommender that answers an error leaves a hole: the rest is kept, the report is not complete, the status keeps its connection code.
func TestGCPScanOneRecommenderFails(t *testing.T) {
	f := &fakeGCP{disks: []string{"zones/us-central1-a"}, byKey: map[string]fakeRecs{
		"us-central1 " + gcSQLIdle.id:    {err: &gcpError{Code: 403, Reason: "IAM_PERMISSION_DENIED"}},
		"us-central1-a " + gcDiskIdle.id: {recs: []gcRec{usdWith(gcName("zones", "us-central1-a", "d1"), -3)}},
	}}
	c, _, marks := newChecks(f)
	rep := c.scan(context.Background(), noOwn)
	if rep == nil || rep.Complete || len(rep.Items) != 1 || len(*marks) != 0 {
		t.Errorf("report %+v marks %v", rep, *marks)
	}
	// more pages than allowed: not complete either
	f.byKey = map[string]fakeRecs{"global " + gcImageIdle.id: {more: true}}
	if rep = c.scan(context.Background(), noOwn); rep.Complete {
		t.Error("a report with pages left is complete")
	}
	// no locations, no report: skip the day
	f.locErr = &gcpError{Code: 403}
	if rep = c.scan(context.Background(), noOwn); rep != nil {
		t.Errorf("report %+v with no locations", rep)
	}
}

// The REST layer: paths, parameters and the fields it reads, against a fake server.
func TestGCPRest(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path+"?"+r.URL.Query().Encode())
		switch {
		case strings.HasSuffix(r.URL.Path, "/aggregated/disks"):
			io.WriteString(w, `{"items":{"zones/us-central1-a":{"disks":[{"name":"secret-name","labels":{"k":"v"}}]},"zones/us-central1-b":{"warning":{"code":"NO_RESULTS_ON_PAGE"}}}}`)
		case strings.HasSuffix(r.URL.Path, "/aggregated/addresses"):
			io.WriteString(w, `{"items":{"regions/europe-west1":{"addresses":[{"name":"x"}]},"global":{"addresses":[]}}}`)
		case strings.Contains(r.URL.Path, "/recommenders/google.compute.image.IdleResourceRecommender/"):
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"code":429,"message":"Quota exceeded for //compute.googleapis.com/projects/`+gcProj+`","errors":[{"reason":"rateLimitExceeded"}],"status":"RESOURCE_EXHAUSTED"}}`)
		case strings.Contains(r.URL.Path, "/recommenders/google.compute.disk.IdleResourceRecommender/") && r.URL.Query().Get("pageToken") == "":
			io.WriteString(w, `{"recommendations":[{"name":"n","description":"free text","targetResources":["`+gcName("zones", "us-central1-a", "d1")+`"],"primaryImpact":{"category":"COST","costProjection":{"cost":{"currencyCode":"USD","units":"-12","nanos":-500000000},"duration":"2592000s"}}}],"nextPageToken":"p2"}`)
		case strings.Contains(r.URL.Path, "/recommenders/google.compute.disk.IdleResourceRecommender/"):
			io.WriteString(w, `{"recommendations":[{"targetResources":["`+gcName("zones", "us-central1-a", "d2")+`"],"primaryImpact":{"costProjection":{"cost":{"currencyCode":"USD","units":"-1"},"duration":"86400s"}}}]}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	c := &gcpClients{project: gcProj, hc: srv.Client(), computeURL: srv.URL + "/compute/v1", recoURL: srv.URL + "/v1"}
	ctx := context.Background()

	d, a, err := c.Locations(ctx)
	if err != nil || !slices.Equal(d, []string{"zones/us-central1-a"}) || !slices.Equal(a, []string{"regions/europe-west1"}) {
		t.Errorf("locations %v %v %v", d, a, err)
	}
	recs, reads, more, err := c.Recs(ctx, "us-central1-a", gcDiskIdle.id, 100, 5)
	if err != nil || reads != 2 || more || len(recs) != 2 || recs[0].Units != -12 || recs[0].Nanos != -500000000 || recs[0].Secs != 2592000 || recs[1].Secs != 86400 {
		t.Errorf("recs %+v reads %d more %v err %v", recs, reads, more, err)
	}
	if _, reads, more, _ = c.Recs(ctx, "us-central1-a", gcDiskIdle.id, 100, 1); reads != 1 || !more {
		t.Errorf("a cap of one page: reads %d more %v", reads, more)
	}
	_, _, _, err = c.Recs(ctx, "global", gcImageIdle.id, 100, 1)
	if gcpHTTP(err) != 429 || gcpCode(err) != "quota" || strings.Contains(err.Error(), gcProj) {
		t.Errorf("429 error %v code %q", err, gcpCode(err))
	}
	for _, g := range gcpGroups(false) {
		if g == "recommender" {
			continue
		}
		if err := c.Probe(ctx, g); err != nil {
			t.Errorf("probe %s: %v", g, err)
		}
	}
	joined := strings.Join(paths, "\n")
	for _, want := range []string{"/compute/v1/projects/" + gcProj + "/aggregated/disks?returnPartialSuccess=true", "/compute/v1/projects/" + gcProj + "/regions?maxResults=1",
		"/compute/v1/projects/" + gcProj + "/zones?maxResults=1", "/aggregated/routers?maxResults=1", "/v1/projects/" + gcProj + "/locations/us-central1-a/recommenders/google.compute.disk.IdleResourceRecommender/recommendations?filter=stateInfo.state+%3D+ACTIVE&pageSize=100"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no request %s in\n%s", want, joined)
		}
	}
}

func TestGCNodeAndPV(t *testing.T) {
	if got := gcNodeID("gce://my-project-123/us-central1-a/gke-node-1"); got != gcName("zones", "us-central1-a", "gke-node-1")+"" && got != "//compute.googleapis.com/projects/my-project-123/zones/us-central1-a/instances/gke-node-1" {
		t.Errorf("node id %q", got)
	}
	for _, bad := range []string{"", "gce://p/z", "gce://my-project-123/us-central1-a/Name;x", "aws:///z/i-1"} {
		if gcNodeID(bad) != "" {
			t.Errorf("node id for %q", bad)
		}
	}
	pv := corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
		Driver: gcPDDriver, VolumeHandle: "projects/my-project-123/zones/us-central1-a/disks/pvc-1"}}}}
	if got := gcPVDisk(pv); got != "//compute.googleapis.com/projects/my-project-123/zones/us-central1-a/disks/pvc-1" {
		t.Errorf("pv disk %q", got)
	}
	pv.Spec.CSI.Driver = "ebs.csi.aws.com"
	if gcPVDisk(pv) != "" {
		t.Error("a disk of another driver")
	}
}
