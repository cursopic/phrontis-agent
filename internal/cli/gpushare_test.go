package cli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cursopic/phrontis/internal/report"
)

// dcgm is one series: GPU index, UUID, model, node, pod ("" = no pod label), p95, avg, peak MiB.
type dcgm struct {
	gpu, uuid, model, host, pod string
	p95, avg, mem               float64
}

func fakeDCGM(t *testing.T, rows []dcgm, queries *[]string) promSource {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		*queries = append(*queries, q)
		var rs []string
		for _, d := range rows {
			v := d.avg
			switch {
			case strings.HasPrefix(q, "quantile_over_time"):
				v = d.p95
			case strings.HasPrefix(q, "max_over_time"):
				v = d.mem
			}
			pod := ""
			if d.pod != "" {
				pod = fmt.Sprintf(`,"namespace":"ml","pod":%q`, d.pod)
			}
			rs = append(rs, fmt.Sprintf(`{"metric":{"gpu":%q,"UUID":%q,"modelName":%q,"Hostname":%q%s},"value":[1,"%v"]}`, d.gpu, d.uuid, d.model, d.host, pod, v))
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[`+strings.Join(rs, ",")+`]}}`)
	}))
	t.Cleanup(srv.Close)
	return promSource{url: srv.URL, history: 7 * 24 * time.Hour}
}

func gpuCluster() ([]report.Node, []report.Pod) {
	res := report.Resources{MilliCPU: 8000, MemBytes: 32 << 30}
	nodes := []report.Node{{Name: "g1", Capacity: res, GPU: 2, Prices: report.Prices{CPUHour: 0.1, GiBHour: 0.1}}}
	pods := []report.Pod{
		{Namespace: "ml", Name: "train-a", Workload: "Deployment/train", Node: "g1", Containers: []report.Container{{Name: "c", GPU: 1}}},
		{Namespace: "ml", Name: "infer-b", Workload: "Deployment/infer", Node: "g1", Containers: []report.Container{{Name: "c", GPU: 1}}},
	}
	return nodes, pods
}

func build(t *testing.T, rows []dcgm) (*gpuSharing, string) {
	var qs []string
	src := fakeDCGM(t, rows, &qs)
	nodes, pods := gpuCluster()
	var warn bytes.Buffer
	g := buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &warn)
	return g, warn.String()
}

func TestGPUSharing(t *testing.T) {
	a100 := "NVIDIA A100-SXM4-40GB"
	g, _ := build(t, []dcgm{
		{"0", "GPU-1", a100, "g1", "train-a", 10, 6, 3000},
		{"1", "GPU-2", a100, "g1", "infer-b", 50, 40, 20000}, // busy: no advice
	})
	if g == nil || len(g.Rows) != 1 {
		t.Fatalf("want 1 row, got %+v", g)
	}
	r := g.Rows[0]
	if r.Replicas != 3 || r.Workload != "Deployment/train" || r.MIGProfile != "1g.5gb" || r.MIGNote != "up to 7 per GPU" {
		t.Errorf("row = %+v", r)
	}
	if want := r.Saving * 3 / 2; want <= 0 || g.Saving != r.Saving {
		t.Errorf("saving %v for row %v", g.Saving, r.Saving)
	}
	var b bytes.Buffer
	renderGPUSharing(&b, g)
	for _, want := range []string{"GPU SHARING, ESTIMATE (not in the cluster total)", "1 GPUs busy under 30% for 7 days", "3 replicas", "profile 1g.5gb"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in\n%s", want, b.String())
		}
	}
}

func TestGPUSharingNone(t *testing.T) {
	if g, _ := build(t, []dcgm{{"0", "GPU-1", "NVIDIA T4", "g1", "train-a", 50, 40, 0}, {"1", "GPU-2", "NVIDIA T4", "g1", "infer-b", 30, 10, 0}}); g != nil {
		t.Errorf("p95 50 and p95 exactly 30 must give no advice, got %+v", g)
	}
}

func TestGPUSharingNoMIGModel(t *testing.T) {
	g, _ := build(t, []dcgm{{"0", "GPU-1", "Tesla T4", "g1", "train-a", 2, 1, 100}, {"1", "GPU-2", "Tesla T4", "g1", "infer-b", 2, 1, 100}})
	if g == nil || len(g.Rows) != 2 || g.Rows[0].MIGProfile != "" || g.Rows[0].Replicas != 7 {
		t.Fatalf("T4: time-slicing only, 7 replicas (clamp), got %+v", g)
	}
	var b bytes.Buffer
	renderGPUSharing(&b, g)
	if strings.Contains(b.String(), "MIG instead") {
		t.Errorf("a model NVIDIA does not document as MIG-capable must not get a MIG line:\n%s", b.String())
	}
}

func TestGPUSharingMIGProfile(t *testing.T) {
	// A100-40GB with a 6 GB peak: 1g.5gb is too small, 1g.10gb fits and the guide lists 4 of them (not 7).
	if p, n, ok := migFor("NVIDIA A100-SXM4-40GB", 6000); !ok || p != "1g.10gb" || n != "up to 4 per GPU" {
		t.Errorf("A100-40GB 6000MiB = %q %q %v", p, n, ok)
	}
	if p, n, ok := migFor("NVIDIA A100-SXM4-40GB", 3000); !ok || p != "1g.5gb" || n != "up to 7 per GPU" {
		t.Errorf("A100-40GB 3000MiB = %q %q %v", p, n, ok)
	}
	// A30: 6000 MiB does not fit 1g.6gb with headroom, so 2g.12gb; no memory metric: smallest + check memory.
	if p, n, ok := migFor("NVIDIA A30", 6000); !ok || p != "2g.12gb" || n != "up to 2 per GPU" {
		t.Errorf("A30 6000MiB = %q %q %v", p, n, ok)
	}
	if p, n, ok := migFor("NVIDIA A30", 0); !ok || p != "1g.6gb" || !strings.Contains(n, "check memory") {
		t.Errorf("A30 unknown memory = %q %q %v", p, n, ok)
	}
	if _, _, ok := migFor("NVIDIA A30", 20000); ok {
		t.Error("a peak above every sub-GPU profile must give no MIG advice")
	}
}

func TestMigKey(t *testing.T) {
	for model, want := range map[string]string{
		"NVIDIA A100-SXM4-40GB": "A100-40", "NVIDIA A100-PCIE-40GB": "A100-40", "NVIDIA A100-SXM4-80GB": "A100-80", "NVIDIA A100 80GB PCIe": "A100-80",
		"NVIDIA A30": "A30", "NVIDIA H100 80GB HBM3": "H100-80", "NVIDIA H100 NVL": "H100-94", "NVIDIA GH200 480GB": "H100-96",
		"NVIDIA H200": "H200", "NVIDIA B200": "B200", "NVIDIA GB200": "GB200", "NVIDIA B300": "B300",
		"NVIDIA H100 PCIe": "", "NVIDIA A100": "", "NVIDIA RTX A3000": "", "NVIDIA RTX A3000 Laptop GPU": "", "NVIDIA A300": "", "Tesla T4": "", "NVIDIA H20": "",
	} {
		if got := migKey(model); got != want {
			t.Errorf("migKey(%q) = %q, want %q", model, got, want)
		}
	}
}

func TestGPUSharingExportedPod(t *testing.T) {
	// the exporter's own pod is in "pod"; the workload is in "exported_pod": use the workload
	nodes, pods := gpuCluster()
	nodes[0].GPU = 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"gpu":"0","UUID":"GPU-1","modelName":"Tesla T4","Hostname":"g1","namespace":"gpu-operator","pod":"dcgm-exporter-x","exported_namespace":"ml","exported_pod":"train-a"},"value":[1,"5"]}]}}`)
	}))
	defer srv.Close()
	pods[0].Containers[0].GPU = 1
	g := buildGPUSharing(context.Background(), promSource{url: srv.URL, history: 7 * 24 * time.Hour}, nodes, pods[:1], report.Prices{}, &bytes.Buffer{})
	if g == nil || len(g.Rows) != 1 || g.Rows[0].Workload != "Deployment/train" {
		t.Errorf("got %+v", g)
	}
}

func TestGPUSharingNoDCGM(t *testing.T) {
	g, warn := build(t, nil)
	if g != nil || !strings.Contains(warn, "No GPU utilisation in Prometheus: install the NVIDIA DCGM exporter") || strings.Count(warn, "\n") != 1 {
		t.Errorf("g=%v warn=%q", g, warn)
	}
}

func TestGPUSharingAlreadyShared(t *testing.T) {
	// two pods on one GPU (time-slicing): the node declares 2 units but DCGM has one device
	nodes, pods := gpuCluster()
	nodes[0].GPU = 2
	var qs []string
	src := fakeDCGM(t, []dcgm{{"0", "GPU-1", "NVIDIA A100-SXM4-40GB", "g1", "train-a", 5, 3, 100}}, &qs)
	if g := buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &bytes.Buffer{}); g != nil {
		t.Errorf("a node with more units than devices is shared already, got %+v", g)
	}
	// one device, one unit, but two labelled pods used it
	nodes[0].GPU = 1
	pods[1].Containers[0].GPU = 1
	src = fakeDCGM(t, []dcgm{{"0", "GPU-1", "NVIDIA A100-SXM4-40GB", "g1", "train-a", 5, 3, 100}, {"0", "GPU-1", "NVIDIA A100-SXM4-40GB", "g1", "infer-b", 5, 3, 100}}, &qs)
	if g := buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &bytes.Buffer{}); g != nil {
		t.Errorf("two pods on one GPU, got %+v", g)
	}
}

func TestGPUSharingSnapshotHolder(t *testing.T) {
	// no pod labels: the one pod that requests every GPU of the node holds them
	nodes, pods := gpuCluster()
	pods = pods[:1]
	pods[0].Containers[0].GPU = 2
	var qs []string
	src := fakeDCGM(t, []dcgm{{"0", "GPU-1", "Tesla T4", "g1", "", 20, 10, 0}, {"1", "GPU-2", "Tesla T4", "g1", "", 20, 10, 0}}, &qs)
	g := buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &bytes.Buffer{})
	if g == nil || len(g.Rows) != 2 || g.Rows[0].Replicas != 2 || g.Rows[0].Workload != "Deployment/train" {
		t.Fatalf("got %+v", g)
	}
	// a pod holding 1 of 2 GPUs, no labels: which GPU is unknown, so none
	pods[0].Containers[0].GPU = 1
	if g := buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &bytes.Buffer{}); g != nil {
		t.Errorf("ambiguous holder must give no advice, got %+v", g)
	}
}

func TestGPUSharingQueriesAndNoGPUNodes(t *testing.T) {
	var qs []string
	src := fakeDCGM(t, nil, &qs)
	src.selector = `cluster="prod"`
	p, a, m := src.gpuQueries()
	for _, want := range []string{`quantile_over_time(0.95, DCGM_FI_DEV_GPU_UTIL{cluster="prod"}[604800s:5m])`, `avg_over_time(DCGM_FI_DEV_GPU_UTIL{cluster="prod"}[604800s])`, `max_over_time(DCGM_FI_DEV_FB_USED{cluster="prod"}[604800s])`} {
		if want != p && want != a && want != m {
			t.Errorf("missing query %s", want)
		}
	}
	nodes, pods := gpuCluster()
	nodes[0].GPU = 0
	if buildGPUSharing(context.Background(), src, nodes, pods, report.Prices{}, &bytes.Buffer{}) != nil || len(qs) != 0 {
		t.Error("a cluster without GPUs must not query Prometheus")
	}
}

func TestTimeSlicingSnippet(t *testing.T) {
	want := "version: v1\nsharing:\n  timeSlicing:\n    resources:\n    - name: nvidia.com/gpu\n      replicas: 3\n"
	if got := timeSlicingSnippet(3); got != want {
		t.Errorf("snippet:\n%s", got)
	}
}
