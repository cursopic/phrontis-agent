package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestGPUUnits(t *testing.T) {
	q := resource.MustParse
	got := gpuUnits(corev1.ResourceList{"nvidia.com/gpu": q("4"), "amd.com/gpu": q("1"), "nvidia.com/mig-1g.5gb": q("7"), "cpu": q("8"), "example.com/gpu": q("9")})
	if got != 12 {
		t.Errorf("gpuUnits = %d, want 12 (4 nvidia + 1 amd + 7 mig, nothing else)", got)
	}
	if gpuUnits(corev1.ResourceList{"cpu": q("2")}) != 0 {
		t.Error("a node without GPUs must count 0")
	}
}

func TestRenderGPU(t *testing.T) {
	var b bytes.Buffer
	renderGPU(&b, report.Report{})
	if b.Len() != 0 {
		t.Errorf("a report without GPUs prints nothing, got %q", b.String())
	}
	renderGPU(&b, report.Report{IdleGPUs: 1, IdleGPUMonthly: 40.88, GPUEstimate: true,
		Workloads: []report.Line{{Namespace: "ml", Workload: "Deployment/train", GPUs: 2, GPUMonthly: 81.76}}})
	for _, want := range []string{"1 idle, 40.88/month", "estimate", "Deployment/train", "81.76"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %q", want, b.String())
		}
	}
}

func TestDeriveFamily(t *testing.T) {
	key := func(region string) pricing.Key { return pricing.Key{Provider: "aws", Region: region, Type: "x"} }
	cpuMem := report.Resources{MilliCPU: 4000, MemBytes: 16 << 30}
	nodes := []report.Node{
		{Name: "a", Capacity: cpuMem, Prices: report.Prices{CPUHour: 0.02, GiBHour: 0.002}},
		{Name: "b", Capacity: cpuMem, Prices: report.Prices{CPUHour: 0.04, GiBHour: 0.004}},
		{Name: "flat", Capacity: cpuMem}, // no cloud price: not a source
		{Name: "g", Capacity: cpuMem, GPU: 4},
		{Name: "other-region", Capacity: cpuMem, GPU: 1},
	}
	keys := map[string]pricing.Key{"a": key("eu"), "b": key("eu"), "flat": key("eu"), "g": key("eu"), "other-region": key("us")}
	deriveFamily(nodes, keys)
	if f := nodes[3].Family; f == nil || !nodes[3].FamilyDerived || f.CPUHour != 0.03 || f.GiBHour != 0.003 {
		t.Errorf("g family = %+v, want the median 0.03 / 0.003", f)
	}
	if nodes[4].Family != nil || nodes[0].Family != nil {
		t.Error("no priced non-GPU node in the region, and non-GPU nodes, keep no family")
	}
	// GPU-only cluster: nothing to derive from
	only := []report.Node{{Name: "g", Capacity: cpuMem, GPU: 2}}
	deriveFamily(only, map[string]pricing.Key{"g": key("eu")})
	if only[0].Family != nil {
		t.Error("a GPU-only cluster keeps the fallback")
	}
}
