package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cursopic/phrontis/internal/report"
)

type rpcText struct {
	Result struct {
		Content []struct{ Text string }
		IsError bool
	}
}

// session runs several tools/call lines through one server (one MCP session) and returns the content blocks of each answer.
func session(t *testing.T, build func() (export, error), eur float64, calls ...[2]string) []rpcText {
	t.Helper()
	var in strings.Builder
	for i, c := range calls {
		in.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('1'+i)) + `,"method":"tools/call","params":{"name":"` + c[0] + `","arguments":` + c[1] + `}}` + "\n")
	}
	var out strings.Builder
	if err := mcpServerEUR(build, "", "", eur).Serve(strings.NewReader(in.String()), &out); err != nil {
		t.Fatal(err)
	}
	var res []rpcText
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r rpcText
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatal(err)
		}
		res = append(res, r)
	}
	return res
}

func wasteExport(window string) export {
	f := func(v float64) *float64 { return &v }
	e := export{Report: report.Report{Nodes: 3, Monthly: 900,
		Namespaces: []report.Line{{Namespace: "shop", Pods: 4, Monthly: 300, CPUPct: f(15), MemPct: f(40)}},
		Workloads:  []report.Line{{Namespace: "shop", Workload: "Deployment/api", Pods: 3, Monthly: 250}, {Namespace: "shop", Workload: "Deployment/web", Pods: 1, Monthly: 50}},
		Recs: []report.Rec{
			{Namespace: "shop", Workload: "Deployment/api", Container: "api", Request: report.Resources{MilliCPU: 2000, MemBytes: 2 << 30}, Recommended: report.Resources{MilliCPU: 300, MemBytes: 2 << 30}, MonthlySaving: 120, MonthlyCost: 200, Explanation: "Sized on the peak."},
			{Namespace: "shop", Workload: "Deployment/web", Container: "web", Request: report.Resources{MilliCPU: 1000, MemBytes: 1 << 30}, Recommended: report.Resources{MilliCPU: 100, MemBytes: 1 << 30}, MonthlySaving: 200, MonthlyCost: 50, Throttled: true},
		}},
		Context: "ctx", Window: window, Samples: 5,
		Consolidation: &report.Consolidation{Verdicts: []report.NodeVerdict{{Node: "n2", Monthly: 138, Empty: true, To: []string{"n1"}}, {Node: "n1", Monthly: 300}}},
		Spot:          &spotReport{Priced: true, Note: "spot", Workloads: []report.SpotLine{{Namespace: "shop", Workload: "Deployment/web", Monthly: 50, Saving: 30}}},
		Storage:       report.Storage{Unbound: []report.UnboundVolume{{Name: "pv-old", Class: "gp3", GiB: 100, Monthly: 8}}}}
	return e
}

func TestWasteReportWindows(t *testing.T) {
	// 14 days: figures, ranked by saving, with the window text.
	e := wasteExport((14 * 24 * time.Hour).String())
	w := buildWaste(e, money{})
	if w.Window != "based on 14 days of samples" || w.Note != "" || len(w.Leaks) != 5 {
		t.Fatalf("14 days: %+v", w)
	}
	wantOrder := []string{"over-requested CPU", "idle node", "over-requested CPU", "no spot", "unattached disk"}
	for i, l := range w.Leaks {
		if l.Cause != wantOrder[i] || l.Rank != i+1 || l.MonthlySaving == nil {
			t.Errorf("leak %d: %+v", i, l)
		}
	}
	if *w.Leaks[0].MonthlySaving != 200 || *w.Leaks[1].MonthlySaving != 138 || *w.Leaks[3].MonthlySaving != 30 || w.ClusterMonthly != 900 {
		t.Errorf("figures differ from the report: %+v", w.Leaks)
	}
	// Euros: the same factor the dashboard applies.
	if x := buildWaste(e, money{0.5}); x.Currency != "EUR" || *x.Leaks[0].MonthlySaving != 100 {
		t.Errorf("eur: %+v", x)
	}
	// One moment (local): the causes and what they cost, no saving figure, and it says so.
	for _, win := range []string{"0s", (3 * 24 * time.Hour).String()} {
		w = buildWaste(wasteExport(win), money{})
		if !strings.Contains(w.Note, "Less than 7 days") || len(w.Leaks) != 5 {
			t.Fatalf("%s: %+v", win, w)
		}
		for _, l := range w.Leaks {
			if l.MonthlySaving != nil {
				t.Errorf("%s: saving figure with short data: %+v", win, l)
			}
		}
		b, _ := json.Marshal(w)
		if strings.Contains(string(b), "MonthlySaving") {
			t.Errorf("%s: JSON has a saving field: %s", win, b)
		}
	}
	if w = buildWaste(wasteExport("0s"), money{}); w.Window != "one moment, not weeks of usage" {
		t.Errorf("local window text: %q", w.Window)
	}
	// Top 10 only, and no cause the data lacks.
	big := wasteExport("0s")
	for i := 0; i < 15; i++ {
		big.Recs = append(big.Recs, report.Rec{Namespace: "n", Workload: "w", Container: string(rune('a' + i)), MonthlySaving: 1, Request: report.Resources{MilliCPU: 5}})
	}
	if w = buildWaste(big, money{}); len(w.Leaks) != 10 {
		t.Errorf("top 10: %d", len(w.Leaks))
	}
	none := buildWaste(export{}, money{})
	if len(none.Leaks) != 0 || len(none.NotCovered) != 2 {
		t.Errorf("empty: %+v", none)
	}
}

func TestExplainCost(t *testing.T) {
	e := wasteExport((14 * 24 * time.Hour).String())
	x, err := explainCost(e, money{}, "shop", "")
	if err != nil || x.MonthlyCost != 300 || x.Pods != 4 || len(x.TopWorkloads) != 2 || x.TopWorkloads[0].Workload != "Deployment/api" {
		t.Fatalf("namespace: %+v %v", x, err)
	}
	// The throttled web rec saves more but is not safe: the fix is the api cut.
	if x.CheapestSafeFix == nil || x.CheapestSafeFix.Container != "api" || *x.CheapestSafeFix.MonthlySaving != 120 || x.CheapestSafeFix.Tool != "patch" {
		t.Fatalf("fix: %+v", x.CheapestSafeFix)
	}
	if int(x.PercentOfNodes) != 33 {
		t.Errorf("share: %v", x.PercentOfNodes)
	}
	x, err = explainCost(e, money{}, "", "web")
	if err != nil || x.Scope != "workload shop/Deployment/web" || x.CheapestSafeFix != nil || !strings.Contains(x.NoFix, "throttled") {
		t.Fatalf("workload: %+v %v", x, err)
	}
	// Short data: the fix has no saving figure.
	x, _ = explainCost(wasteExport("0s"), money{}, "shop", "")
	if x.CheapestSafeFix == nil || x.CheapestSafeFix.MonthlySaving != nil || !strings.Contains(x.Note, "Less than 7 days") {
		t.Fatalf("short: %+v", x)
	}
	if _, err = explainCost(e, money{}, "nope", ""); err == nil {
		t.Error("unknown namespace accepted")
	}
	e.Workloads = append(e.Workloads, report.Line{Namespace: "other", Workload: "Deployment/web"})
	if _, err = explainCost(e, money{}, "", "web"); err == nil || !strings.Contains(err.Error(), "not unique") {
		t.Errorf("ambiguous: %v", err)
	}
}

func TestMCPDescriptionsAndHint(t *testing.T) {
	build := func() (export, error) { return wasteExport("0s"), nil }
	srv := mcpServerEUR(build, "", "", 0)
	if len(srv.Tools) != 9 {
		t.Fatalf("tools: %d", len(srv.Tools))
	}
	for _, tl := range srv.Tools {
		if !strings.HasSuffix(tl.Description, "Read-only. Returns data about your cluster to your AI agent and its model provider. In local mode Phrontis receives nothing.") {
			t.Errorf("%s: description does not end with Legal's line: %q", tl.Name, tl.Description)
		}
	}
	var out strings.Builder
	if err := srv.Serve(strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"), &out); err != nil || strings.Count(out.String(), `"readOnlyHint":true`) != 9 {
		t.Fatalf("readOnlyHint: %v %s", err, out.String())
	}
	const hint = "Sign up free to keep history and see real waste over 14 days: https://app.phrontis.ai/?utm_source=agent-skill"
	// An error does not use up the hint; the first answer gets it after the answer; later answers do not.
	rs := session(t, build, 0, [2]string{"patch", `{"namespace":"x","workload":"y","container":"z"}`}, [2]string{"waste_report", `{}`}, [2]string{"explain_cost", `{"namespace":"shop"}`}, [2]string{"cost_summary", `{}`})
	if !rs[0].Result.IsError || len(rs[0].Result.Content) != 1 {
		t.Errorf("error answer: %+v", rs[0])
	}
	c := rs[1].Result.Content
	if len(c) != 2 || c[1].Text != hint || strings.Contains(c[0].Text, "Sign up") || !strings.Contains(c[0].Text, "one moment, not weeks of usage") {
		t.Errorf("first answer: %+v", c)
	}
	for _, r := range rs[2:] {
		if len(r.Result.Content) != 1 {
			t.Errorf("hint repeated: %+v", r.Result.Content)
		}
	}
}

// ---- No network except the Kubernetes API --------------------------------------------------------------------------------
//
// How it works. The test runs the real `phrontis mcp` path (serveMCPIO: flags, kubeconfig lookup, client-go, report assembly,
// tool call) against a fake Kubernetes API (httptest) that the KUBECONFIG file points to. The fake cluster has an AWS node, a
// pod, so a pricer that was switched on would call the AWS price list. Any other connection fails the test:
//   - http.DefaultTransport and http.DefaultClient.Transport are replaced by a trap that lets through only the kubeconfig
//     server's host:port and records everything else (the pricing clients use the default transport); a canary request proves
//     the trap trips;
//   - net.DefaultResolver is replaced by one whose dialer fails the test, so no DNS lookup (a connection to anything by name)
//     goes unnoticed; the kube server is a 127.0.0.1 address and needs no lookup;
//   - the fake API records every request: only GET, only /api, /apis and /version paths, so the process reads the cluster and
//     writes nothing.
// A custom *http.Client built with its own transport and a literal IP would escape the trap; code review of new network
// code in internal/cli is the guard for that, and the DNS trap catches every name.

type netTrap struct {
	mu    sync.Mutex
	hits  []string
	allow string            // host:port of the fake Kubernetes API: the one destination let through
	next  http.RoundTripper // the real transport, used for that one destination
}

func (n *netTrap) hit(s string) { n.mu.Lock(); n.hits = append(n.hits, s); n.mu.Unlock() }

func (n *netTrap) RoundTrip(r *http.Request) (*http.Response, error) {
	if n.allow != "" && r.URL.Host == n.allow {
		return n.next.RoundTrip(r)
	}
	n.hit("http " + r.URL.String())
	return nil, errors.New("blocked by test")
}

func kubeList(kind string, items ...string) string {
	api := "v1"
	switch kind {
	case "DeploymentList", "ReplicaSetList", "StatefulSetList", "DaemonSetList":
		api = "apps/v1"
	case "JobList":
		api = "batch/v1"
	case "PodDisruptionBudgetList":
		api = "policy/v1"
	case "HorizontalPodAutoscalerList":
		api = "autoscaling/v2"
	case "StorageClassList":
		api = "storage.k8s.io/v1"
	}
	return `{"kind":"` + kind + `","apiVersion":"` + api + `","metadata":{},"items":[` + strings.Join(items, ",") + `]}`
}

func TestMCPLocalModeOnlyTalksToKubeAPI(t *testing.T) {
	t.Run("default flags", func(t *testing.T) {
		if hits, kube := runMCPAgainstFakeKube(t, nil); len(hits) > 0 || len(kube) == 0 {
			t.Fatalf("local mode contacted something other than the Kubernetes API: %v (kube requests: %d)", hits, len(kube))
		} else {
			for _, k := range kube {
				if !strings.HasPrefix(k, "GET /api") && k != "GET /version" {
					t.Errorf("unexpected Kubernetes request: %s", k)
				}
			}
		}
	})
	// Negative control: with --cloud-prices the same run must reach the AWS price host. The trap refuses the connection,
	// so nothing leaves the machine; the hit proves the trap sees real traffic, not only the canary.
	t.Run("negative control: --cloud-prices", func(t *testing.T) {
		hits, _ := runMCPAgainstFakeKube(t, []string{"--cloud-prices"})
		if !slices.ContainsFunc(hits, func(h string) bool { return strings.Contains(h, "pricing.us-east-1.amazonaws.com") }) {
			t.Fatalf("trap saw no hit on the AWS price host: %v", hits)
		}
	})
}

// runMCPAgainstFakeKube runs the MCP tools with args against a fake Kubernetes API and returns what the trap recorded
// (everything except the kube server) and the kube requests.
func runMCPAgainstFakeKube(t *testing.T, args []string) (hits, kube []string) {
	trap := &netTrap{}
	oldT, oldC, oldR := http.DefaultTransport, http.DefaultClient.Transport, net.DefaultResolver
	http.DefaultTransport, http.DefaultClient.Transport = trap, trap
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		trap.hit("dns " + addr)
		return nil, errors.New("blocked by test")
	}}
	defer func() { http.DefaultTransport, http.DefaultClient.Transport, net.DefaultResolver = oldT, oldC, oldR }()

	// Canary: the trap really fires for the default client, the default transport and a name lookup.
	http.Get("http://canary.invalid/")
	(&http.Client{}).Get("http://canary2.invalid/")
	net.LookupHost("canary3.invalid")
	var web, dns int
	for _, h := range trap.hits {
		if strings.HasPrefix(h, "http ") {
			web++
		} else {
			dns++
		}
	}
	if web != 2 || dns == 0 { // the resolver may try several servers, so count DNS hits loosely
		t.Fatalf("trap does not catch: %v", trap.hits)
	}
	trap.hits = nil

	var kmu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kmu.Lock()
		kube = append(kube, r.Method+" "+r.URL.Path)
		kmu.Unlock()
		p := r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		kind := map[string]string{"nodes": "NodeList", "pods": "PodList", "persistentvolumes": "PersistentVolumeList", "services": "ServiceList",
			"limitranges": "LimitRangeList", "resourcequotas": "ResourceQuotaList", "poddisruptionbudgets": "PodDisruptionBudgetList",
			"horizontalpodautoscalers": "HorizontalPodAutoscalerList", "persistentvolumeclaims": "PersistentVolumeClaimList",
			"replicasets": "ReplicaSetList", "deployments": "DeploymentList", "statefulsets": "StatefulSetList", "daemonsets": "DaemonSetList", "jobs": "JobList", "storageclasses": "StorageClassList", "namespaces": "NamespaceList"}
		res := p[strings.LastIndex(p, "/")+1:]
		switch {
		case res == "nodes" && strings.Contains(p, "metrics"):
			w.Write([]byte(`{"kind":"NodeMetricsList","apiVersion":"metrics.k8s.io/v1beta1","metadata":{},"items":[]}`))
		case res == "pods" && strings.Contains(p, "metrics"):
			w.Write([]byte(`{"kind":"PodMetricsList","apiVersion":"metrics.k8s.io/v1beta1","metadata":{},"items":[{"metadata":{"name":"api-1","namespace":"shop"},"timestamp":"2026-12-02T10:00:00Z","window":"30s","containers":[{"name":"api","usage":{"cpu":"100m","memory":"256Mi"}}]}]}`))
		case res == "nodes":
			w.Write([]byte(kubeList("NodeList", `{"metadata":{"name":"n1","labels":{"node.kubernetes.io/instance-type":"m5.xlarge","topology.kubernetes.io/region":"us-east-1"}},"spec":{"providerID":"aws:///us-east-1a/i-0abc"},"status":{"capacity":{"cpu":"4","memory":"16Gi"},"allocatable":{"cpu":"4","memory":"16Gi"}}}`)))
		case res == "pods":
			w.Write([]byte(kubeList("PodList", `{"metadata":{"name":"api-1","namespace":"shop"},"spec":{"nodeName":"n1","containers":[{"name":"api","resources":{"requests":{"cpu":"2","memory":"2Gi"}}}]},"status":{"phase":"Running"}}`)))
		case kind[res] != "":
			w.Write([]byte(kubeList(kind[res])))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	trap.allow, trap.next = srv.Listener.Addr().String(), oldT // client-go reaches the kubeconfig server through the default transport
	cfg := filepath.Join(t.TempDir(), "kubeconfig")
	os.WriteFile(cfg, []byte("apiVersion: v1\nkind: Config\ncurrent-context: c\nclusters:\n- name: c\n  cluster: {server: "+srv.URL+"}\ncontexts:\n- name: c\n  context: {cluster: c, user: u}\nusers:\n- name: u\n  user: {}\n"), 0o600)
	t.Setenv("KUBECONFIG", cfg)
	t.Setenv("HOME", t.TempDir())

	var in strings.Builder
	for i, c := range []string{"cost_summary", "cost_by_namespace", "rightsizing", "spot_candidates", "node_savings", "waste_report", "explain_cost"} {
		args := `{}`
		if c == "explain_cost" {
			args = `{"namespace":"shop"}`
		}
		in.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('1'+i)) + `,"method":"tools/call","params":{"name":"` + c + `","arguments":` + args + `}}` + "\n")
	}
	var out strings.Builder
	// The default run passes no flags on purpose: cloud prices must be off by default in local mode.
	if err := serveMCPIO(args, strings.NewReader(in.String()), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 7 {
		t.Fatalf("answers: %d\n%s", len(lines), out.String())
	}
	for i, l := range lines {
		var r rpcText
		if err := json.Unmarshal([]byte(l), &r); err != nil || r.Result.IsError {
			t.Fatalf("call %d failed: %v %s", i, err, l)
		}
	}
	if !strings.Contains(lines[5], "one moment, not weeks of usage") || !strings.Contains(lines[0], "agent-skill") {
		t.Errorf("answers: %s", lines[5])
	}
	return trap.hits, kube
}
