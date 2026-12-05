package cli

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

func TestPriceNodesFallsBackOnError(t *testing.T) {
	flat := report.Prices{CPUHour: 0.03, GiBHour: 0.004}
	c := report.Resources{MilliCPU: 2000, MemBytes: 8 << 30}
	nodes := []report.Node{{Name: "a", Capacity: c}, {Name: "b", Capacity: c}, {Name: "c", Capacity: c}, {Name: "d", Capacity: c}}
	bad := pricing.Key{Provider: "aws", Region: "r", Type: "bad"}
	good := pricing.Key{Provider: "azure", Region: "r", Type: "good"}
	keys := map[string]pricing.Key{"a": bad, "b": bad, "c": good} // d has no key
	f := &fakePricer{calls: map[pricing.Key]int{}, fail: "bad"}
	var warn strings.Builder
	np := priceNodes(context.Background(), f, nodes, keys, flat, &warn)

	if want := "phrontis: no cloud price for aws bad in r: boom; using flat prices\n"; warn.String() != want {
		t.Errorf("warnings = %q, want exactly one line %q", warn.String(), want)
	}
	if f.calls[bad] != 1 || f.calls[good] != 1 {
		t.Errorf("each key must be looked up once: %v", f.calls)
	}
	flatHourly := flat.Monthly(c) / report.HoursPerMonth
	want := []NodePrice{{"a", "flat", flatHourly}, {"b", "flat", flatHourly}, {"c", "fake", 0.2}, {"d", "flat", flatHourly}}
	for i := range want {
		if np[i] != want[i] {
			t.Errorf("np[%d] = %+v, want %+v", i, np[i], want[i])
		}
	}
	if nodes[0].Prices != (report.Prices{}) || nodes[3].Prices != (report.Prices{}) || nodes[2].Prices == (report.Prices{}) {
		t.Errorf("only node c should carry its own prices: %+v", nodes)
	}

	var out strings.Builder
	render(&out, report.Build(nodes, nil, flat), flat, np, 1, 0, false)
	for _, s := range []string{"3 flat", "1 fake", "USD list prices"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("render lacks %q:\n%s", s, out.String())
		}
	}
}

func TestRenderNoRecsHasNoWhy(t *testing.T) {
	var out strings.Builder
	render(&out, report.Report{}, report.Prices{}, nil, 1, 0, false)
	if strings.Contains(out.String(), "WHY") || !strings.Contains(out.String(), "no rightsizing changes") {
		t.Errorf("empty recs:\n%s", out.String())
	}
	out.Reset()
	render(&out, report.Report{Recs: []report.Rec{{Workload: "d/a", Container: "c", Explanation: "because"}}}, report.Prices{}, nil, 1, 0, false)
	if !strings.Contains(out.String(), "\nWHY\n") || !strings.Contains(out.String(), "because") {
		t.Errorf("with recs:\n%s", out.String())
	}
}

func TestRenderNotes(t *testing.T) {
	r := report.Report{Recs: []report.Rec{{Workload: "Deployment/db", Container: "pg", Pods: 1,
		Request: report.Resources{MilliCPU: 180, MemBytes: 256 << 20}, Limit: report.Resources{MilliCPU: 180, MemBytes: 512 << 20},
		Recommended: report.Resources{MilliCPU: 204, MemBytes: 666 << 20}, OOMKilled: true, Throttled: true}}}
	var out strings.Builder
	render(&out, r, report.Prices{}, nil, 2016, 7*24*time.Hour, true)
	for _, s := range []string{"p95 CPU, peak memory of 2016 sample(s) over 168h0m0s\n", "p95 CPU +20%, peak memory +30%",
		"OOM-killed; CPU-throttled; CPU limit 180m → 204m; mem limit 512Mi → 666Mi"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("report lacks %q:\n%s", s, out.String())
		}
	}
}

// svc is a Service in namespace shop; lbClass, lbType and typ are optional, ingress says whether the balancer is provisioned.
func svc(name, lbClass, lbType string, typ corev1.ServiceType, ingress bool) *corev1.Service {
	if typ == "" {
		typ = corev1.ServiceTypeLoadBalancer
	}
	s := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: corev1.ServiceSpec{Type: typ}}
	if lbClass != "" {
		s.Spec.LoadBalancerClass = &lbClass
	}
	if lbType != "" {
		s.Annotations = map[string]string{"service.beta.kubernetes.io/aws-load-balancer-type": lbType}
	}
	if ingress {
		s.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "x.example"}}
	}
	return s
}

func TestKarpenterSection(t *testing.T) {
	one := map[string]pricing.Key{"n1": {Provider: "aws", Region: "eu-central-1", Type: "m5.large"}}
	offers := nodeOffers(context.Background(), &fakePricer{}, one, io.Discard)
	var got []string
	for _, o := range offers {
		got = append(got, o.Type+"/"+o.Family)
	}
	// Only amd64 c/m/r types: no burstable, GPU, Graviton or metal.
	if strings.Join(got, " ") != "c5.large/c5 m5.large/m5" {
		t.Fatalf("offers = %v", got)
	}
	two := map[string]pricing.Key{"n1": one["n1"], "n2": {Provider: "aws", Region: "us-east-1", Type: "m5.large"}}
	if nodeOffers(context.Background(), &fakePricer{}, two, io.Discard) != nil || nodeOffers(context.Background(), nil, one, io.Discard) != nil {
		t.Error("several regions or no pricer must give no offers")
	}

	mk := func(name, wl string) report.Pod {
		return report.Pod{Namespace: "shop", Name: name, Workload: wl, Containers: []report.Container{{Name: "app", Request: report.Resources{MilliCPU: 500, MemBytes: 256 << 20}}}}
	}
	pods := []report.Pod{mk("web-1", "Deployment/web"), mk("web-2", "Deployment/web"), mk("db-0", "StatefulSet/db")}
	pool := report.BuildNodePool(pods, nil, offers, 100)
	var sb strings.Builder
	y, err := nodePoolYAML(pool)
	if err != nil {
		t.Fatal(err)
	}
	renderKarpenter(&sb, &karpenter{pool, y})
	out := sb.String()
	for _, want := range []string{"KARPENTER", "100.00/month now", "2 × c5.large", "50% of it on spot-safe nodes", "spot savings are in the SPOT section",
		"shop/StatefulSet/db", "kind: NodePool", "values:\n            - c5\n            - m5\n", "- on-demand\n", "name: phrontis-spot\n", "- spot\n", "effect: NoSchedule\n", "weight: 1\n", "- amd64\n",
		"consolidateAfter: 1m", "WhenEmptyOrUnderutilized", "# Set nodeClassRef.name to your EC2NodeClass"} {
		if !strings.Contains(out, want) {
			t.Errorf("section lacks %q:\n%s", want, out)
		}
	}
	// Nothing spot-safe: only on-demand is allowed.
	if y, err := nodePoolYAML(report.BuildNodePool(pods[2:], nil, offers, 0)); err != nil || !strings.Contains(y, "- on-demand\n") || strings.Contains(y, "spot") {
		t.Errorf("yaml = %s", y)
	}
	sb.Reset()
	renderKarpenter(&sb, nil)
	if sb.Len() != 0 {
		t.Error("no simulation must print nothing")
	}
}

// Spec 035: the text report names each way the nodes are managed and the groups add up to the cluster line.
func TestRenderNodeModes(t *testing.T) {
	m := report.Resources{MilliCPU: 2000, MemBytes: 8 << 30}
	nodes := []report.Node{
		{Name: "a", Capacity: m, Labels: map[string]string{"karpenter.sh/nodepool": "p"}},
		{Name: "b", Capacity: m, Labels: map[string]string{"eks.amazonaws.com/nodegroup": "ng"}},
		{Name: "c", Capacity: m},
	}
	flat := report.Prices{CPUHour: 0.04, GiBHour: 0.005}
	var out bytes.Buffer
	render(&out, report.Build(nodes, nil, flat), flat, nil, 1, 0, false)
	for _, want := range []string{"node mgmt 1 node(s) Karpenter · ", " 1 node(s) Managed node group · ", " 1 node(s) Not determined · "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "EKS Auto Mode") {
		t.Errorf("a mode with no nodes is listed:\n%s", out.String())
	}
}

// When every node is "Not determined" the node-mode line would only repeat the cluster total: it is left out.
func TestRenderNodeModesAllUnknown(t *testing.T) {
	m := report.Resources{MilliCPU: 2000, MemBytes: 8 << 30}
	flat := report.Prices{CPUHour: 0.04, GiBHour: 0.005}
	var out bytes.Buffer
	render(&out, report.Build([]report.Node{{Name: "a", Capacity: m}, {Name: "b", Capacity: m}}, nil, flat), flat, nil, 1, 0, false)
	if strings.Contains(out.String(), "node mgmt") || strings.Contains(out.String(), "Not determined") {
		t.Errorf("an all-unknown node mode is printed:\n%s", out.String())
	}
}
