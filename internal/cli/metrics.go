package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cursopic/phrontis/internal/report"
)

// S96: read-only Prometheus gauges from the agent's own latest sample. Off unless --metrics-port is set.
// The agent holds no prices (the API prices samples), so these are resource figures, not money: cores and bytes.
// Text exposition format 0.0.4, written by hand: https://prometheus.io/docs/instrumenting/exposition_formats/

// maxMetricNamespaces bounds the series: the busiest namespaces by requested CPU keep their name, the rest sum into "_other" (not a valid namespace name, so it never collides).
const maxMetricNamespaces = 100

type metricsStore struct {
	mu      sync.RWMutex
	cluster string
	body    string
}

// agentMetrics is set by agent() when --metrics-port is given; a nil store ignores updates.
var agentMetrics *metricsStore

func (m *metricsStore) update(nodes []report.Node, pods []report.Pod) {
	if m == nil {
		return
	}
	body := renderMetrics(m.cluster, nodes, pods)
	m.mu.Lock()
	m.body = body
	m.mu.Unlock()
}

func (m *metricsStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.mu.RLock()
	body := m.body
	m.mu.RUnlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	io.WriteString(w, body) // empty until the first sample: a valid, empty exposition
}

type nsFigures struct{ req, used, save report.Resources }

func renderMetrics(cluster string, nodes []report.Node, pods []report.Pod) string {
	var capacity, req, idle report.Resources
	reqNode, burstNode := map[string]report.Resources{}, map[string]report.Resources{}
	byNS := map[string]*nsFigures{}
	for _, p := range pods {
		f := byNS[p.Namespace]
		if f == nil {
			f = &nsFigures{}
			byNS[p.Namespace] = f
		}
		for _, c := range p.Containers {
			f.req.MilliCPU += c.Request.MilliCPU
			f.req.MemBytes += c.Request.MemBytes
			reqNode[p.Node] = sum(reqNode[p.Node], c.Request)
			if c.HasUsage {
				f.used = sum(f.used, c.Usage)
				burstNode[p.Node] = sum(burstNode[p.Node], report.Resources{
					MilliCPU: max(c.Usage.MilliCPU-c.Request.MilliCPU, 0), MemBytes: max(c.Usage.MemBytes-c.Request.MemBytes, 0)})
			}
		}
	}
	for _, n := range nodes {
		capacity = sum(capacity, n.Capacity)
		r, b := reqNode[n.Name], burstNode[n.Name]
		req = sum(req, r)
		idle = sum(idle, report.Resources{
			MilliCPU: max(n.Capacity.MilliCPU-r.MilliCPU-b.MilliCPU, 0), MemBytes: max(n.Capacity.MemBytes-r.MemBytes-b.MemBytes, 0)})
	}
	// Same recommendation math as the report; zero prices, because only the resource difference is exposed.
	for _, rec := range report.Build(nodes, pods, report.Prices{}).Recs {
		if f := byNS[rec.Namespace]; f != nil {
			k := int64(rec.Pods)
			f.save.MilliCPU += max(rec.Request.MilliCPU-rec.Recommended.MilliCPU, 0) * k
			f.save.MemBytes += max(rec.Request.MemBytes-rec.Recommended.MemBytes, 0) * k
		}
	}
	names := make([]string, 0, len(byNS))
	for ns := range byNS {
		names = append(names, ns)
	}
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(byNS[b].req.MilliCPU, byNS[a].req.MilliCPU), cmp.Compare(a, b))
	})
	if len(names) > maxMetricNamespaces {
		other := &nsFigures{}
		for _, ns := range names[maxMetricNamespaces:] {
			f := byNS[ns]
			other.req, other.used, other.save = sum(other.req, f.req), sum(other.used, f.used), sum(other.save, f.save)
		}
		names = names[:maxMetricNamespaces]
		byNS["_other"] = other
		names = append(names, "_other")
	}
	slices.Sort(names) // a stable order keeps scrapes and the golden test diffable

	var b strings.Builder
	gauge := func(name, help string, series func(emit func(labels string, v float64))) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		series(func(labels string, v float64) { fmt.Fprintf(&b, "%s{%s} %g\n", name, labels, v) })
	}
	cl := `cluster="` + esc(cluster) + `"`
	one := func(v float64) func(func(string, float64)) { return func(e func(string, float64)) { e(cl, v) } }
	perNS := func(get func(*nsFigures) float64) func(func(string, float64)) {
		return func(e func(string, float64)) {
			for _, ns := range names {
				e(cl+`,namespace="`+esc(ns)+`"`, get(byNS[ns]))
			}
		}
	}
	c, g := func(r report.Resources) float64 { return float64(r.MilliCPU) / 1000 }, func(r report.Resources) float64 { return float64(r.MemBytes) }
	gauge("phrontis_cluster_capacity_cores", "CPU capacity of all nodes.", one(c(capacity)))
	gauge("phrontis_cluster_capacity_bytes", "Memory capacity of all nodes.", one(g(capacity)))
	gauge("phrontis_cluster_requested_cores", "CPU requested by pods on listed nodes.", one(c(req)))
	gauge("phrontis_cluster_requested_bytes", "Memory requested by pods on listed nodes.", one(g(req)))
	gauge("phrontis_cluster_idle_cores", "CPU on nodes that no pod requests or bursts into.", one(c(idle)))
	gauge("phrontis_cluster_idle_bytes", "Memory on nodes that no pod requests or bursts into.", one(g(idle)))
	gauge("phrontis_namespace_requested_cores", "CPU requested by the pods of a namespace.", perNS(func(f *nsFigures) float64 { return c(f.req) }))
	gauge("phrontis_namespace_requested_bytes", "Memory requested by the pods of a namespace.", perNS(func(f *nsFigures) float64 { return g(f.req) }))
	gauge("phrontis_namespace_used_cores", "CPU used by the pods of a namespace (current sample).", perNS(func(f *nsFigures) float64 { return c(f.used) }))
	gauge("phrontis_namespace_used_bytes", "Memory used by the pods of a namespace (current sample).", perNS(func(f *nsFigures) float64 { return g(f.used) }))
	gauge("phrontis_recommendation_saving_cores", "CPU requests that rightsizing recommendations would free in a namespace.", perNS(func(f *nsFigures) float64 { return c(f.save) }))
	gauge("phrontis_recommendation_saving_bytes", "Memory requests that rightsizing recommendations would free in a namespace.", perNS(func(f *nsFigures) float64 { return g(f.save) }))
	return b.String()
}

func sum(a, b report.Resources) report.Resources {
	return report.Resources{MilliCPU: a.MilliCPU + b.MilliCPU, MemBytes: a.MemBytes + b.MemBytes}
}

// esc escapes a label value as the exposition format asks: backslash, double quote, newline.
func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// serveMetrics listens on host:port (IPv6-safe) until ctx ends. A bind failure is returned at once, so a bad address crash-loops the pod.
func serveMetrics(ctx context.Context, host string, port int, m *metricsStore, log io.Writer) error {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("--metrics-host/--metrics-port: %w", err)
	}
	srv := &http.Server{Handler: m, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(log, "phrontis agent: metrics server:", err)
		}
	}()
	fmt.Fprintf(log, "phrontis agent: metrics on http://%s/metrics\n", ln.Addr())
	return nil
}
