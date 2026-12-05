package report

import (
	"math"
	"testing"
)

func TestModeOf(t *testing.T) {
	for _, c := range []struct {
		name   string
		labels map[string]string
		want   Mode
	}{
		{"karpenter", map[string]string{"karpenter.sh/nodepool": "default"}, ModeKarpenter},
		{"auto mode", map[string]string{"eks.amazonaws.com/compute-type": "auto"}, ModeAutoMode},
		{"auto mode also carries the nodepool label", map[string]string{"eks.amazonaws.com/compute-type": "auto", "karpenter.sh/nodepool": "general-purpose"}, ModeAutoMode},
		{"managed node group", map[string]string{"eks.amazonaws.com/nodegroup": "ng-1", "eks.amazonaws.com/nodegroup-image": "ami-1"}, ModeNodeGroup},
		{"node group and nodepool contradict", map[string]string{"eks.amazonaws.com/nodegroup": "ng-1", "karpenter.sh/nodepool": "default"}, ModeUnknown},
		{"node group and auto mode contradict", map[string]string{"eks.amazonaws.com/nodegroup": "ng-1", "eks.amazonaws.com/compute-type": "auto"}, ModeUnknown},
		{"no labels", nil, ModeUnknown},
		{"other labels only", map[string]string{"kubernetes.io/os": "linux", "cloud.google.com/gke-nodepool": "p"}, ModeUnknown},
		{"compute-type with another value is not auto mode", map[string]string{"eks.amazonaws.com/compute-type": "ec2"}, ModeUnknown},
	} {
		if got := ModeOf(c.labels); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestKeepNodeLabels(t *testing.T) {
	if KeepNodeLabels(map[string]string{"kubernetes.io/hostname": "a", "topology.kubernetes.io/zone": "z"}) != nil {
		t.Error("labels that tell no mode were kept")
	}
	got := KeepNodeLabels(map[string]string{"kubernetes.io/hostname": "a", "karpenter.sh/nodepool": "p"})
	if len(got) != 1 || got["karpenter.sh/nodepool"] != "p" {
		t.Errorf("kept %v", got)
	}
}

func TestBuildNodeModes(t *testing.T) {
	m5 := Resources{MilliCPU: 2000, MemBytes: 8 << 30}
	node := func(name string, labels map[string]string) Node {
		return Node{Name: name, Capacity: m5, Labels: labels}
	}
	nodes := []Node{
		node("k1", map[string]string{"karpenter.sh/nodepool": "a"}),
		node("k2", map[string]string{"karpenter.sh/nodepool": "b"}),
		node("a1", map[string]string{"eks.amazonaws.com/compute-type": "auto", "karpenter.sh/nodepool": "general-purpose"}),
		node("g1", map[string]string{"eks.amazonaws.com/nodegroup": "ng"}),
		node("g2", map[string]string{"eks.amazonaws.com/nodegroup": "ng"}),
		node("g3", map[string]string{"eks.amazonaws.com/nodegroup": "ng"}),
		node("both", map[string]string{"eks.amazonaws.com/nodegroup": "ng", "karpenter.sh/nodepool": "a"}),
		node("bare", nil),
	}
	price := func(n Node) float64 {
		if n.Name == "k1" {
			return 100
		}
		return 70.5
	}
	lines := BuildNodeModes(nodes, price)
	want := []NodeModeLine{{ModeKarpenter, 2, 170.5}, {ModeAutoMode, 1, 70.5}, {ModeNodeGroup, 3, 211.5}, {ModeUnknown, 2, 141}}
	if len(lines) != len(want) {
		t.Fatalf("lines = %+v", lines)
	}
	var nn int
	var sum float64
	for i, l := range lines {
		if l.Mode != want[i].Mode || l.Nodes != want[i].Nodes || math.Abs(l.Monthly-want[i].Monthly) > 1e-9 {
			t.Errorf("line %d = %+v, want %+v", i, l, want[i])
		}
		nn += l.Nodes
		sum += l.Monthly
	}
	if nn != len(nodes) || math.Abs(sum-(100+70.5*7)) > 1e-9 {
		t.Errorf("groups hold %d nodes, %.2f; want %d, %.2f", nn, sum, len(nodes), 100+70.5*7)
	}
	if got := BuildNodeModes(nil, price); got != nil {
		t.Errorf("no nodes: %+v", got)
	}
}

func TestBuildNodeModesSumEqualsReportMonthly(t *testing.T) {
	m5 := Resources{MilliCPU: 2000, MemBytes: 8 << 30}
	nodes := []Node{
		{Name: "a", Capacity: m5, Labels: map[string]string{"karpenter.sh/nodepool": "p"}},
		{Name: "b", Capacity: m5, Prices: Prices{CPUHour: 0.07, GiBHour: 0.011}, Labels: map[string]string{"eks.amazonaws.com/nodegroup": "g"}},
		{Name: "c", Capacity: Resources{MilliCPU: 8000, MemBytes: 32 << 30}, GPU: 4},
	}
	r := Build(nodes, nil, Prices{CPUHour: 0.04, GiBHour: 0.005})
	var sum float64
	var n int
	for _, l := range r.NodeModes {
		sum += l.Monthly
		n += l.Nodes
	}
	if n != r.Nodes || math.Abs(sum-r.Monthly) > 1e-9 {
		t.Errorf("modes %d nodes %.6f, report %d nodes %.6f", n, sum, r.Nodes, r.Monthly)
	}
}

func TestNodeModesTellSomething(t *testing.T) {
	for _, c := range []struct {
		lines []NodeModeLine
		want  bool
	}{
		{nil, false},
		{[]NodeModeLine{{Mode: ModeUnknown, Nodes: 3}}, false},
		{[]NodeModeLine{{Mode: ModeNodeGroup, Nodes: 3}}, true},
		{[]NodeModeLine{{Mode: ModeKarpenter, Nodes: 1}, {Mode: ModeUnknown, Nodes: 2}}, true},
	} {
		if got := NodeModesTellSomething(c.lines); got != c.want {
			t.Errorf("%v: got %v, want %v", c.lines, got, c.want)
		}
	}
}
