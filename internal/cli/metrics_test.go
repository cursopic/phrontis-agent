package cli

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cursopic/phrontis/internal/report"
)

func metricsFixture() ([]report.Node, []report.Pod) {
	nodes := []report.Node{{Name: "n1", Capacity: report.Resources{MilliCPU: 4000, MemBytes: 8 << 30}}}
	pods := []report.Pod{{Namespace: "shop", Name: "web-1", Workload: "web", Node: "n1", Containers: []report.Container{{
		Name: "app", Request: report.Resources{MilliCPU: 2000, MemBytes: 4 << 30}, Usage: report.Resources{MilliCPU: 200, MemBytes: 1 << 30}, HasUsage: true}}}}
	return nodes, pods
}

func TestMetricsGolden(t *testing.T) {
	nodes, pods := metricsFixture()
	got := renderMetrics(`prod "eu"`, nodes, pods)
	want := `# HELP phrontis_cluster_capacity_cores CPU capacity of all nodes.
# TYPE phrontis_cluster_capacity_cores gauge
phrontis_cluster_capacity_cores{cluster="prod \"eu\""} 4
# HELP phrontis_cluster_capacity_bytes Memory capacity of all nodes.
# TYPE phrontis_cluster_capacity_bytes gauge
phrontis_cluster_capacity_bytes{cluster="prod \"eu\""} 8.589934592e+09
`
	if !strings.HasPrefix(got, want) {
		t.Fatalf("golden prefix differs:\n%s", got)
	}
	for _, line := range []string{
		`phrontis_cluster_idle_cores{cluster="prod \"eu\""} 2`,
		`phrontis_namespace_requested_cores{cluster="prod \"eu\"",namespace="shop"} 2`,
		`phrontis_namespace_used_cores{cluster="prod \"eu\"",namespace="shop"} 0.2`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %q in\n%s", line, got)
		}
	}
	if want := `phrontis_recommendation_saving_cores{cluster="prod \"eu\"",namespace="shop"} 1.76`; !strings.Contains(got, want+"\n") {
		t.Errorf("a container asking 2 cores and using 0.2 must give a saving:\n%s", got)
	}
	// Only gauges, names carry a unit, labels are cluster and namespace only.
	for _, l := range strings.Split(strings.TrimSpace(got), "\n") {
		switch {
		case strings.HasPrefix(l, "# TYPE "):
			if !strings.HasSuffix(l, " gauge") {
				t.Errorf("not a gauge: %s", l)
			}
		case strings.HasPrefix(l, "# HELP "):
		default:
			name := l[:strings.IndexByte(l, '{')]
			if !strings.HasPrefix(name, "phrontis_") || !(strings.HasSuffix(name, "_cores") || strings.HasSuffix(name, "_bytes")) {
				t.Errorf("bad metric name %q", name)
			}
			if strings.Contains(l, "pod=") || strings.Contains(l, "workload=") {
				t.Errorf("unbounded label: %s", l)
			}
		}
	}
}

func TestMetricsCardinalityBound(t *testing.T) {
	nodes, _ := metricsFixture()
	var pods []report.Pod
	for i := range maxMetricNamespaces + 50 {
		pods = append(pods, report.Pod{Namespace: "ns-" + strings.Repeat("x", i), Name: "p", Node: "n1",
			Containers: []report.Container{{Name: "c", Request: report.Resources{MilliCPU: 1}}}})
	}
	got := renderMetrics("c", nodes, pods)
	if n := strings.Count(got, "phrontis_namespace_requested_cores{"); n != maxMetricNamespaces+1 {
		t.Fatalf("namespace series = %d, want %d (the top ones and \"other\")", n, maxMetricNamespaces+1)
	}
	if !strings.Contains(got, `namespace="_other"} 0.05`) {
		t.Fatal("the 50 cut-off namespaces (1m each) must sum into other")
	}
}

// A real namespace called "other" must not merge with the overflow bucket.
func TestMetricsOverflowNoCollision(t *testing.T) {
	nodes, _ := metricsFixture()
	pods := []report.Pod{{Namespace: "other", Name: "p", Node: "n1", Containers: []report.Container{{Name: "c", Request: report.Resources{MilliCPU: 5000}}}}}
	for i := range maxMetricNamespaces + 5 {
		pods = append(pods, report.Pod{Namespace: "ns-" + strings.Repeat("x", i), Name: "p", Node: "n1", Containers: []report.Container{{Name: "c", Request: report.Resources{MilliCPU: 1}}}})
	}
	got := renderMetrics("c", nodes, pods)
	for _, s := range []string{`namespace="other"} 5`, `namespace="_other"} 0.006`} {
		if strings.Count(got, `phrontis_namespace_requested_cores{cluster="c",`+s) != 1 {
			t.Errorf("want exactly one %q in\n%s", s, got)
		}
	}
	seen := map[string]bool{}
	for _, l := range strings.Split(got, "\n") {
		if i := strings.LastIndexByte(l, ' '); i > 0 && !strings.HasPrefix(l, "#") {
			if seen[l[:i]] {
				t.Errorf("duplicate series %s", l[:i])
			}
			seen[l[:i]] = true
		}
	}
}

func TestMetricsMethodAndIPv6(t *testing.T) {
	m := &metricsStore{cluster: "c"}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest("POST", "/metrics", nil))
	if rec.Code != 405 {
		t.Fatalf("POST = %d, want 405", rec.Code)
	}
	var log strings.Builder
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := serveMetrics(ctx, "::1", 0, m, &log); err != nil {
		t.Skip("no IPv6 loopback:", err)
	}
	if !strings.Contains(log.String(), "http://[::1]:") {
		t.Fatalf("log = %q", log.String())
	}
}

func TestMetricsEndpoint(t *testing.T) {
	nodes, pods := metricsFixture()
	m := &metricsStore{cluster: "c"}
	var off *metricsStore
	off.update(nodes, pods) // off: no-op
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Body.Len() != 0 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("before the first sample: %q %v", rec.Body.String(), rec.Header())
	}
	m.update(nodes, pods)
	rec = httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	t.Log("\n" + strings.Join(strings.Split(rec.Body.String(), "\n")[:10], "\n"))
	if !strings.Contains(rec.Body.String(), "phrontis_cluster_capacity_cores") {
		t.Fatal(rec.Body.String())
	}
	rec = httptest.NewRecorder()
	m.ServeHTTP(rec, httptest.NewRequest("GET", "/other", nil))
	if rec.Code != 404 {
		t.Fatal(rec.Code)
	}
}
