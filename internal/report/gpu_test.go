package report

import (
	"encoding/json"
	"strings"
	"testing"
)

var gpuNodeRes = Resources{8000, 32 * gi}

func gpuPod(name, wl, node string, gpus int64) Pod {
	return Pod{Namespace: "ml", Name: name, Workload: wl, Node: node, Containers: []Container{{Name: "c", Request: Resources{1000, 4 * gi}, GPU: gpus}}}
}

// 4 GPUs, 3 requested, family rates known: GPU price = (node - cpu and memory at family rates) / 4.
func TestGPUCost(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	fam := Prices{CPUHour: 0.01, GiBHour: 0.002}
	nodes := []Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 4, Family: &fam}}
	pods := []Pod{gpuPod("a", "Deployment/train", "g1", 2), gpuPod("b", "Deployment/infer", "g1", 1)}
	r := Build(nodes, pods, flat)

	total := flat.Monthly(gpuNodeRes)
	unit := (total - fam.Monthly(gpuNodeRes)) / 4
	near(t, "cluster", r.Monthly, total)
	near(t, "idle gpu money", r.IdleGPUMonthly, unit)
	if r.IdleGPUs != 1 || r.GPUEstimate {
		t.Fatalf("idle gpus %d estimate %v, want 1 false", r.IdleGPUs, r.GPUEstimate)
	}
	var train Line
	for _, l := range r.Workloads {
		if l.Workload == "Deployment/train" {
			train = l
		}
	}
	near(t, "train gpu", train.GPUMonthly, 2*unit)
	near(t, "train total", train.Monthly, 2*unit+fam.Monthly(Resources{1000, 4 * gi}))
	if train.GPUs != 2 || train.GPUEstimate {
		t.Errorf("train line %+v", train)
	}
	near(t, "lines + idle = node", r.Namespaces[0].Monthly+r.IdleMonthly, total)
}

// No family rate: the whole node price is on the GPUs, marked estimate; CPU and memory cost 0.
func TestGPUNoFamilyRate(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	r := Build([]Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 4}}, []Pod{gpuPod("a", "Deployment/train", "g1", 1)}, flat)
	total := flat.Monthly(gpuNodeRes)
	near(t, "train", r.Workloads[0].Monthly, total/4)
	near(t, "idle gpu", r.IdleGPUMonthly, 3*total/4)
	near(t, "idle", r.IdleMonthly, 3*total/4)
	if !r.GPUEstimate || !r.Workloads[0].GPUEstimate {
		t.Error("no family rate must be marked estimate")
	}
}

// Family CPU and memory above the node price: the GPU price is clamped to 0, never negative, and marked estimate.
func TestGPUClamp(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	fam := Prices{CPUHour: 0.5, GiBHour: 0.5}
	r := Build([]Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 2, Family: &fam}}, []Pod{gpuPod("a", "Deployment/train", "g1", 1)}, flat)
	near(t, "gpu money", r.Workloads[0].GPUMonthly, 0)
	near(t, "idle gpu money", r.IdleGPUMonthly, 0)
	if !r.GPUEstimate {
		t.Error("clamped price must be marked estimate")
	}
	near(t, "lines + idle = node", r.Namespaces[0].Monthly+r.IdleMonthly, flat.Monthly(gpuNodeRes))
}

// MIG slices are counted as the node declares them: 7 units, 2 requested.
func TestGPUMig(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	fam := Prices{CPUHour: 0.01, GiBHour: 0.002}
	r := Build([]Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 7, Family: &fam}}, []Pod{gpuPod("a", "Deployment/mig", "g1", 2)}, flat)
	unit := (flat.Monthly(gpuNodeRes) - fam.Monthly(gpuNodeRes)) / 7
	if r.IdleGPUs != 5 {
		t.Fatalf("idle %d, want 5", r.IdleGPUs)
	}
	near(t, "idle", r.IdleGPUMonthly, 5*unit)
}

// A node without GPUs and a report without GPUs: nothing new in the report or its JSON.
func TestNoGPUUnchanged(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	nodes := []Node{{Name: "n1", Capacity: Resources{4000, 8 * gi}}}
	pods := []Pod{{Namespace: "shop", Name: "w", Workload: "Deployment/w", Node: "n1", Containers: []Container{{Name: "c", Request: Resources{1000, 2 * gi}}}}}
	r := Build(nodes, pods, flat)
	near(t, "cost", r.Workloads[0].Monthly, flat.Monthly(Resources{1000, 2 * gi}))
	b, _ := json.Marshal(r)
	if s := string(b); strings.Contains(s, "GPU") {
		t.Errorf("a report without GPUs mentions GPU: %s", s)
	}
}

// An old sample has no GPU fields: it decodes, and a node that declares none is not a GPU node.
func TestGPUOldSample(t *testing.T) {
	var n Node
	var p Pod
	if err := json.Unmarshal([]byte(`{"Name":"n1","Capacity":{"MilliCPU":4000,"MemBytes":8589934592}}`), &n); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"Containers":[{"Name":"c","Request":{"MilliCPU":100}}]}`), &p); err != nil {
		t.Fatal(err)
	}
	if n.GPU != 0 || n.Family != nil || p.Containers[0].GPU != 0 {
		t.Errorf("old sample got GPU: %+v %+v", n, p)
	}
	if b, _ := json.Marshal(n); strings.Contains(string(b), "GPU") {
		t.Errorf("a node without GPUs must not encode GPU: %s", b)
	}
}

// A borrowed family rate gives CPU and memory their cost and still marks the GPU price an estimate, but not "no rate".
func TestGPUDerivedFamily(t *testing.T) {
	flat := Prices{CPUHour: 0.03, GiBHour: 0.004}
	fam := Prices{CPUHour: 0.01, GiBHour: 0.002}
	r := Build([]Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 4, Family: &fam, FamilyDerived: true}}, []Pod{gpuPod("a", "Deployment/train", "g1", 1)}, flat)
	if !r.GPUEstimate || r.GPUNoRate || !r.Workloads[0].GPUEstimate {
		t.Errorf("estimate %v noRate %v", r.GPUEstimate, r.GPUNoRate)
	}
	near(t, "gpu", r.Workloads[0].GPUMonthly, (flat.Monthly(gpuNodeRes)-fam.Monthly(gpuNodeRes))/4)
	if Build([]Node{{Name: "g1", Capacity: gpuNodeRes, GPU: 4}}, nil, flat).GPUNoRate == false {
		t.Error("no family: noRate")
	}
}
