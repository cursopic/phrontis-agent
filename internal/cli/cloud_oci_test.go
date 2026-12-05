package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/oracle/oci-go-sdk/v65/common"

	corev1 "k8s.io/api/core/v1"
)

const (
	ociComp = "ocid1.compartment.oc1..aaaaaaaa7e3c1d9f0b2a4c6e8d0f1a3b5c7e9d1f3a5b7c9d1e3f5a7b9c1d3e5f"
	ociVM   = "ocid1.instance.oc1.eu-frankfurt-1.antheljtvx4l5ricjvqyxlmqfsgfxgqaxkywvnv2ct3rqfyxqmx4ndnqovsa"
	ociVol  = "ocid1.volume.oc1.eu-frankfurt-1.abtheljtvx4l5ricjvqyxlmqfsgfxgqaxkywvnv2ct3rqfyxqmx4ndnqovsa"
	ociBoot = "ocid1.bootvolume.oc1.eu-frankfurt-1.abtheljtvx4l5ricjvqyxlmqfsgfxgqaxkywvnv2ct3rqfyxqmx4ndnqovsa"
)

func TestOCIEnabled(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	ok := map[string]string{"PHRONTIS_OCI_REGION": "eu-frankfurt-1", "PHRONTIS_OCI_COMPARTMENT_ID": ociComp}
	if !ociEnabled(env(ok)) {
		t.Fatal("a region and a compartment must enable it")
	}
	for name, m := range map[string]map[string]string{
		"nothing":      {},
		"no region":    {"PHRONTIS_OCI_COMPARTMENT_ID": ociComp},
		"no comp":      {"PHRONTIS_OCI_REGION": "eu-frankfurt-1"},
		"bad region":   {"PHRONTIS_OCI_REGION": "Frankfurt", "PHRONTIS_OCI_COMPARTMENT_ID": ociComp},
		"bad comp":     {"PHRONTIS_OCI_REGION": "eu-frankfurt-1", "PHRONTIS_OCI_COMPARTMENT_ID": ociVM},
		"bad home":     {"PHRONTIS_OCI_REGION": "eu-frankfurt-1", "PHRONTIS_OCI_COMPARTMENT_ID": ociComp, "PHRONTIS_OCI_HOME_REGION": "x/y"},
		"comp is name": {"PHRONTIS_OCI_REGION": "eu-frankfurt-1", "PHRONTIS_OCI_COMPARTMENT_ID": "prod"},
	} {
		if ociEnabled(env(m)) {
			t.Errorf("%s enabled it", name)
		}
	}
	ok["PHRONTIS_OCI_HOME_REGION"] = "us-ashburn-1"
	if !ociEnabled(env(ok)) {
		t.Error("a home region must be allowed")
	}
}

// fakeOCI answers Cloud Advisor: two categories (cost and security), three pages of actions.
func fakeOCI(t *testing.T, status int) (*ociClients, *[]string) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path+"?"+r.URL.RawQuery)
		if status != 200 {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"code":"NotAuthorizedOrNotFound","message":"user ocid1.user.oc1..SECRETUSER may not read the tenancy Acme Corp"}`)
			return
		}
		switch r.URL.Path {
		case "/20200606/categories":
			fmt.Fprint(w, `{"items":[{"id":"ocid1.optimizercategory.oc1..cost","name":"cost-management","description":"SECRET-DESC"},{"id":"ocid1.optimizercategory.oc1..sec","name":"security"}]}`)
		case "/20200606/resourceActions":
			switch r.URL.Query().Get("page") {
			case "":
				w.Header().Set("Opc-Next-Page", "p2")
				fmt.Fprintf(w, `{"items":[{"categoryId":"ocid1.optimizercategory.oc1..cost","resourceId":%q,"name":"SECRET-NAME","estimatedCostSaving":12.5,"action":{"description":"SECRET-ACTION"}},{"categoryId":"ocid1.optimizercategory.oc1..sec","resourceId":%q,"estimatedCostSaving":99}]}`, ociVM, ociVol)
			case "p2":
				fmt.Fprintf(w, `{"items":[{"categoryId":"ocid1.optimizercategory.oc1..cost","resourceId":%q,"estimatedCostSaving":3.25},{"categoryId":"ocid1.optimizercategory.oc1..cost","resourceId":"x"}]}`, ociVol)
			}
		}
	}))
	t.Cleanup(srv.Close)
	return &ociClients{call: plainDo(srv), host: srv.URL, comp: ociComp}, &seen
}

func TestOCIActionsReadsOnlyCostAndOnlyIDAndSaving(t *testing.T) {
	c, seen := fakeOCI(t, 200)
	acts, whole, err := c.Actions(context.Background())
	if err != nil || !whole {
		t.Fatalf("err %v whole %v", err, whole)
	}
	if len(acts) != 2 || acts[0] != (ociAction{ociVM, 12.5}) || acts[1] != (ociAction{ociVol, 3.25}) {
		t.Errorf("actions %+v", acts)
	}
	for _, s := range *seen {
		if !strings.Contains(s, "compartmentId=ocid1.compartment") || !strings.Contains(s, "compartmentIdInSubtree=true") {
			t.Errorf("request without the compartment scope: %s", s)
		}
	}
	if len(*seen) != 3 || !strings.Contains((*seen)[1], "status=PENDING") {
		t.Errorf("requests %v", *seen)
	}
}

func TestOCIActionsStopsAtPageCap(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "categories") {
			fmt.Fprint(w, `{"items":[{"id":"c","name":"Cost management"}]}`)
			return
		}
		n++
		w.Header().Set("Opc-Next-Page", "more")
		fmt.Fprint(w, `{"items":[]}`)
	}))
	defer srv.Close()
	_, whole, err := (&ociClients{call: plainDo(srv), host: srv.URL, comp: ociComp}).Actions(context.Background())
	if err != nil || whole || n != ociMaxPages {
		t.Errorf("err %v whole %v pages %d", err, whole, n)
	}
}

func TestOCIErrorGivesCodeOnly(t *testing.T) {
	c, _ := fakeOCI(t, 404)
	for _, err := range []error{c.Probe(context.Background(), "advisor"), func() error { _, _, e := c.Actions(context.Background()); return e }()} {
		if err == nil {
			t.Fatal("want an error")
		}
		got := codeOf(err)
		if got != "NotEnrolledOrNoAccess" {
			t.Errorf("code %q", got)
		}
		if s := got + err.Error(); strings.Contains(s, "SECRET") || strings.Contains(s, "Acme") {
			t.Errorf("message leaked: %s", s)
		}
	}
	for status, want := range map[int]string{401: "Unauthenticated", 403: "PermissionDenied", 404: "NotFound", 429: "TooManyRequests", 500: "HTTP500"} {
		if got := ociCode(&ociError{Code: status}); got != want {
			t.Errorf("%d gives %q, want %q", status, got, want)
		}
	}
	if got := ociCode(&ociError{Code: 404, Reason: "NotFound"}); got != "NotFound" {
		t.Errorf("another 404 changed: %q", got)
	}
	if got := ociCode(&ociError{Code: 403, Reason: "NotAuthorizedOrNotFound"}); got != "NotAuthorizedOrNotFound" {
		t.Errorf("a 403 changed: %q", got)
	}
	if got := ociCode(&ociError{Code: 400, Reason: "a sentence with spaces"}); got != "HTTP400" {
		t.Errorf("a sentence became the code %q", got)
	}
	if ociCode(errors.New("x")) != "" {
		t.Error("a plain error is not an Oracle error")
	}
}

func TestOCIProbeGroups(t *testing.T) {
	c, _ := fakeOCI(t, 200)
	if err := c.Probe(context.Background(), "advisor"); err != nil {
		t.Error(err)
	}
	if err := c.Probe(context.Background(), "instances"); err == nil {
		t.Error("an unknown group must fail: the agent reads nothing outside the list")
	}
	if got := ociGroups(); len(got) != 1 || got[0] != "advisor" {
		t.Errorf("groups %v", got)
	}
}

func TestOCIConvert(t *testing.T) {
	own := clusterIDs{Instances: map[string]bool{ociVM: true}, Volumes: map[string]bool{ociVol: true}}
	got := ociConvert([]ociAction{
		{ociVM, 10}, {ociVM, 40.126}, // the same resource twice: the larger one, once
		{ociVol, 5}, {ociBoot, 7},
		{"ocid1.dbsystem.oc1..aaaaaaaaaaaaaaaaaaaaaaaa", 9},
		{"ocid1.weirdthing.oc1.iad.aaaaaaaaaaaaaaaaaaaaaaaa", 8},
		{"my-bucket", 5},                           // a name, not an OCID
		{"ocid1.instance.oc1.iad.shortid", 5},      // too short
		{"ocid1.instance.oc1.iad.AAAAAAAAAAAA", 5}, // upper case
		{"ocid1.instance.oc1.iad.aaaaaaaaaaaa/../x", 5},
		{ociVM + "\n", 5},
		{"ocid1.instance.oc1.iad." + strings.Repeat("a", 300), 5},
		{ociBoot + "x", 0}, {ociVol, -1}, {ociVol, 2e9},
	}, own)
	want := map[string]adviceItem{
		ociVM:   {Action: "Review", Type: "OciInstance", ID: ociVM, Region: "eu-frankfurt-1", Saving: 40.13, Own: true},
		ociVol:  {Action: "Review", Type: "OciVolume", ID: ociVol, Region: "eu-frankfurt-1", Saving: 5, Own: true},
		ociBoot: {Action: "Review", Type: "OciBootVolume", ID: ociBoot, Region: "eu-frankfurt-1", Saving: 7},
		"ocid1.dbsystem.oc1..aaaaaaaaaaaaaaaaaaaaaaaa":      {Action: "Review", Type: "OciDatabase", ID: "ocid1.dbsystem.oc1..aaaaaaaaaaaaaaaaaaaaaaaa", Region: "global", Saving: 9},
		"ocid1.weirdthing.oc1.iad.aaaaaaaaaaaaaaaaaaaaaaaa": {Action: "Review", Type: "OciResource", ID: "ocid1.weirdthing.oc1.iad.aaaaaaaaaaaaaaaaaaaaaaaa", Region: "iad", Saving: 8},
	}
	if len(got) != len(want) {
		t.Fatalf("%d items %+v", len(got), got)
	}
	for _, it := range got {
		if it != want[it.ID] {
			t.Errorf("item %+v, want %+v", it, want[it.ID])
		}
	}
}

type fakeActions struct {
	acts  []ociAction
	whole bool
	err   error
}

func (f fakeActions) Actions(context.Context) ([]ociAction, bool, error) {
	return f.acts, f.whole, f.err
}

func TestOCIScan(t *testing.T) {
	own := func() (clusterIDs, error) { return clusterIDs{}, nil }
	var log bytes.Buffer
	if r := (ociAdviceChecks{api: fakeActions{err: &ociError{Code: 403, Reason: "NotAuthorizedOrNotFound"}}, comp: ociComp, log: &log}).scan(context.Background(), own); r != nil || !strings.Contains(log.String(), "NotAuthorizedOrNotFound") {
		t.Errorf("an error gives no report and a code in the log: %v %q", r, log.String())
	}
	if r := (ociAdviceChecks{api: fakeActions{}, comp: ociComp, log: &log}).scan(context.Background(), func() (clusterIDs, error) { return clusterIDs{}, errors.New("x") }); r != nil {
		t.Error("without the cluster's own ids there is no report")
	}
	var acts []ociAction
	for i := range 600 {
		acts = append(acts, ociAction{fmt.Sprintf("ocid1.volume.oc1.iad.%060d", i+1), float64(i + 1)})
	}
	r := (ociAdviceChecks{api: fakeActions{acts: acts, whole: true}, comp: ociComp, log: &log}).scan(context.Background(), own)
	if r == nil || r.Cloud != "oci" || r.Account != ociComp || len(r.Items) != adviceMax || r.Complete || r.Items[0].Saving != 600 {
		t.Fatalf("report %+v", r)
	}
	b, _ := json.Marshal(r.Items[0])
	for _, k := range []string{`"Action"`, `"Type"`, `"ID"`, `"Region"`, `"Saving"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("item json misses %s: %s", k, b)
		}
	}
	if r := (ociAdviceChecks{api: fakeActions{whole: true}, comp: ociComp, log: &log}).scan(context.Background(), own); r == nil || !r.Complete || len(r.Items) != 0 {
		t.Errorf("an empty answer (Advisor has no data in the first week) is a complete empty report: %+v", r)
	}
}

func TestOCINodeAndPV(t *testing.T) {
	for in, want := range map[string]string{ociVM: ociVM, "oci://" + ociVM: ociVM, "aws:///eu-west-1a/i-0abc": "", "gce://p/z/n": "", ociVol: "", "x" + ociVM: "", ociVM + "/": ""} {
		if got := ociNodeID(in); got != want {
			t.Errorf("node %q gives %q", in, got)
		}
	}
	pv := func(driver, handle string) corev1.PersistentVolume {
		return corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: handle}}}}
	}
	if ociPVVolume(pv(ociBVDriver, ociVol)) != ociVol || ociPVVolume(pv(ociBVDriver, ociBoot)) != "" || ociPVVolume(pv("fss.csi.oraclecloud.com", ociVol)) != "" || ociPVVolume(corev1.PersistentVolume{}) != "" {
		t.Error("only a volume OCID of the Block Volume driver is a PV volume")
	}
}

// plainDo is the test call: no signing, just the server client.
func plainDo(srv *httptest.Server) func(context.Context, *http.Request) (*http.Response, error) {
	return func(_ context.Context, r *http.Request) (*http.Response, error) { return srv.Client().Do(r) }
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

func TestOCICallFailureCodes(t *testing.T) {
	secret := "https://auth.example/token?access_token=SECRETSECRETSECRETSECRETSECRET " + ociVM
	cases := map[string]error{
		"IdentityFailed": &ociIdentityError{errors.New("token exchange " + secret)},
		"Timeout":        fmt.Errorf("sign: %w", context.DeadlineExceeded),
		"Network":        &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		"Error":          errors.New("something " + secret),
	}
	cases["Timeout2"] = &net.OpError{Op: "read", Err: timeoutErr{}}
	cases["IdentityFailed2"] = &ociIdentityError{context.DeadlineExceeded} // a timeout inside the token exchange is an identity problem
	cases["Network2"] = &net.DNSError{Err: "no such host", Name: "x.oraclecloud.com"}
	for name, cause := range cases {
		want := strings.TrimRight(name, "2")
		var log bytes.Buffer
		c := &ociClients{log: &log, host: "https://h", call: func(context.Context, *http.Request) (*http.Response, error) { return nil, cause }}
		_, err := c.get(context.Background(), "/categories", url.Values{}, &struct{}{})
		if got := codeOf(err); got != want {
			t.Errorf("%s: code %q, want %q", name, got, want)
		}
		for _, s := range []string{err.Error(), log.String()} {
			if strings.Contains(s, "SECRET") || strings.Contains(s, "ocid1") || strings.Contains(s, "access_token") || strings.Contains(s, "https://auth") {
				t.Errorf("%s: sensitive text in %q", name, s)
			}
		}
		if !strings.Contains(log.String(), want) {
			t.Errorf("%s: log lacks the code: %q", name, log.String())
		}
	}
}

type refreshableFake struct{ common.ConfigurationProvider }

func (refreshableFake) Refreshable() bool { return true }

func TestOCIIdentityProvKeepsRefreshable(t *testing.T) {
	var p common.ConfigurationProvider = ociIdentityProv{refreshableFake{}}
	if r, ok := p.(common.RefreshableConfigurationProvider); !ok || !r.Refreshable() {
		t.Error("the wrapper must stay refreshable when the provider is")
	}
	if (ociIdentityProv{nil}).Refreshable() {
		t.Error("a provider without Refreshable is not refreshable")
	}
	if got := ociLogReason(errors.New("plain")); !strings.HasPrefix(got, "*errors.errorString:") {
		t.Errorf("log type %q", got)
	}
}
