package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

func ctrl(kind, name string) []metav1.OwnerReference {
	t := true
	return []metav1.OwnerReference{{Kind: kind, Name: name, Controller: &t}}
}

func pod(name, owner, ownerName, node, cpu string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name, OwnerReferences: ctrl(owner, ownerName)},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "app",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

func pv(name, class, driver, phase, claimNS, claim string, size string) *corev1.PersistentVolume {
	v := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{StorageClassName: class,
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.PersistentVolumePhase(phase)},
	}
	if driver != "" {
		v.Spec.CSI = &corev1.CSIPersistentVolumeSource{Driver: driver}
	}
	if claim != "" { // a Released PV keeps its claimRef; only Bound ones count as claimed
		v.Spec.ClaimRef = &corev1.ObjectReference{Namespace: claimNS, Name: claim}
	}
	return v
}

func TestCollect(t *testing.T) {
	db := pod("db-0", "StatefulSet", "db", "n1", "500m")
	db.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	db.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app",
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}}}
	db.Labels = map[string]string{"app": "db"}
	db.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}, {Name: "tmp"}}
	web := pod("web-7d9-a", "ReplicaSet", "web-7d9", "n1", "250m")
	web.Labels = map[string]string{"app": "web", "tier": "front"}
	web.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")} // raised by the webhook
	webRS := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-7d9", OwnerReferences: ctrl("Deployment", "web")}}
	webRS.Spec.Template.Spec.Containers = []corev1.Container{{Name: "app", Resources: corev1.ResourceRequirements{
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}}}} // the manifest's
	cs := fake.NewClientset(
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"},
			Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}},
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "none"},
			Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "ghost"}}}},
		&policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "dev", Name: "wrong-ns"},
			Spec: policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{
			"node.kubernetes.io/instance-type": "m5.large", "topology.kubernetes.io/region": "eu-central-1"}},
			Spec: corev1.NodeSpec{ProviderID: "aws:///eu-central-1a/i-0abc"}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")}}},
		webRS,
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "nightly-123", OwnerReferences: ctrl("CronJob", "nightly")}},
		web,
		pod("nightly-123-x", "Job", "nightly-123", "n1", "1"),
		db,
		pod("pending", "StatefulSet", "db", "", "500m"), // not scheduled yet: no node, no cost
		pod("etcd-n1", "Node", "n1", "n1", "100m"),      // static pod mirrored by the kubelet
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast"}, Parameters: map[string]string{"type": "io2"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "plain"}},
		pv("pv-io2", "fast", "ebs.csi.aws.com", "Bound", "shop", "data", "10Gi"),
		pv("pv-default", "plain", "ebs.csi.aws.com", "Bound", "shop", "logs", "20Gi"),
		pv("pv-released", "plain", "ebs.csi.aws.com", "Released", "shop", "old", "5Gi"),
		pv("pv-host", "standard", "", "Bound", "dev", "scratch", "1Gi"),
		pv("pv-noclass", "gone", "ebs.csi.aws.com", "Available", "", "", "2Gi"),
		svc("classic", "", "", "", true),
		svc("annot-nlb", "", "nlb-ip", "", true),
		svc("class-nlb", "eks.amazonaws.com/nlb", "", "", true),
		svc("other-class", "example.com/other", "nlb", "", true),
		svc("odd-annot", "", "internal", "", true),
		svc("pending", "", "", "", false),
		svc("clusterip", "", "", corev1.ServiceTypeClusterIP, true),
	)
	// The fake metrics clientset cannot list objects seeded into it, so answer the list directly.
	mc := &metricsfake.Clientset{}
	mc.AddReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &metricsv1beta1.PodMetricsList{Items: []metricsv1beta1.PodMetrics{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-7d9-a"},
			Containers: []metricsv1beta1.ContainerMetrics{{Name: "app", Usage: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("40m"), corev1.ResourceMemory: resource.MustParse("100Mi")}}},
		}}}, nil
	})

	nodes, pods, keys, vols, lbs, pdbs, samples, err := collect(context.Background(), cs, mc, 0)
	if err != nil {
		t.Fatal(err)
	}
	if samples != 1 || len(nodes) != 1 || nodes[0].Capacity != (report.Resources{MilliCPU: 4000, MemBytes: 8 << 30}) {
		t.Fatalf("samples=%d nodes=%+v", samples, nodes)
	}
	if len(keys) != 1 || keys["n1"] != (pricing.Key{Provider: "aws", Region: "eu-central-1", Type: "m5.large"}) {
		t.Fatalf("keys = %+v", keys)
	}
	got := map[string]report.Container{}
	for _, p := range pods {
		got[p.Workload] = p.Containers[0]
		if p.Static != (p.Workload == "Pod/etcd-n1") {
			t.Errorf("%s: static = %v", p.Workload, p.Static)
		}
	}
	if want := []report.PDB{{Namespace: "shop", Name: "web", Workloads: []string{"Deployment/web"}}}; !reflect.DeepEqual(pdbs, want) {
		t.Errorf("pdbs = %+v, want %+v", pdbs, want)
	}
	for _, p := range pods {
		if want := map[string][]string{"StatefulSet/db": {"data"}}[p.Workload]; !slices.Equal(p.PVCs, want) {
			t.Errorf("%s: PVCs = %v, want %v", p.Workload, p.PVCs, want)
		}
	}
	want := map[string]report.Container{
		"Deployment/web": {Name: "app", AllowPrivEsc: true, Request: report.Resources{MilliCPU: 250}, Limit: report.Resources{MemBytes: 1 << 30},
			Usage: report.Resources{MilliCPU: 40, MemBytes: 100 << 20}, HasUsage: true, ManifestMemLimit: 512 << 20},
		"CronJob/nightly": {Name: "app", AllowPrivEsc: true, Request: report.Resources{MilliCPU: 1000}},
		"StatefulSet/db":  {Name: "app", AllowPrivEsc: true, Request: report.Resources{MilliCPU: 500}, Limit: report.Resources{MilliCPU: 1000, MemBytes: 512 << 20}, OOMKilled: true},
		"Pod/etcd-n1":     {Name: "app", AllowPrivEsc: true, Request: report.Resources{MilliCPU: 100}},
	}
	if len(pods) != 4 || len(got) != len(want) {
		t.Fatalf("pods = %+v", pods)
	}
	for wl, c := range want {
		if !reflect.DeepEqual(got[wl], c) {
			t.Errorf("%s: got %+v, want %+v", wl, got[wl], c)
		}
	}

	wantVols := map[string]report.Volume{
		"pv-io2":      {Name: "pv-io2", Namespace: "shop", Claim: "data", Bytes: 10 << 30, Type: "io2", Class: "fast"},
		"pv-default":  {Name: "pv-default", Namespace: "shop", Claim: "logs", Bytes: 20 << 30, Type: "gp3", Class: "plain"},
		"pv-released": {Name: "pv-released", Bytes: 5 << 30, Type: "gp3", Class: "plain"},
		"pv-host":     {Name: "pv-host", Namespace: "dev", Claim: "scratch", Bytes: 1 << 30, Class: "standard"},
		"pv-noclass":  {Name: "pv-noclass", Bytes: 2 << 30, Class: "gone"},
	}
	if len(vols) != len(wantVols) {
		t.Fatalf("vols = %+v", vols)
	}
	for _, v := range vols {
		if v != wantVols[v.Name] {
			t.Errorf("%s: got %+v, want %+v", v.Name, v, wantVols[v.Name])
		}
	}
	fp := &fakePricer{calls: map[pricing.Key]int{}}
	ebs := ebsPrices(context.Background(), fp, vols, keys, io.Discard)
	if ebs["io2"] != 0.1 || ebs["gp3"] != 0.1 || len(ebs) != 2 {
		t.Errorf("ebs prices = %v", ebs)
	}
	if got := ebsPrices(context.Background(), fp, vols, map[string]pricing.Key{"a": {Provider: "aws", Region: "r1"}, "b": {Provider: "aws", Region: "r2"}}, io.Discard); len(got) != 0 {
		t.Errorf("two regions must leave EBS unpriced, got %v", got)
	}
	st := report.BuildStorage(vols, ebs)
	var so strings.Builder
	renderStorage(&so, st)
	t.Log("\n" + so.String())
	for _, s := range []string{"shop  ", "(unclaimed: no PVC bound)", "dev", "1 unpriced"} {
		if !strings.Contains(so.String(), s) {
			t.Errorf("storage lacks %q:\n%s", s, so.String())
		}
	}

	wantLBs := map[string]string{"classic": "classic", "annot-nlb": "nlb", "class-nlb": "nlb", "other-class": "unknown", "odd-annot": "unknown"}
	if len(lbs) != len(wantLBs) {
		t.Fatalf("lbs = %+v", lbs)
	}
	for _, l := range lbs {
		if l.Namespace != "shop" || l.Kind != wantLBs[l.Name] {
			t.Errorf("lb %+v, want kind %q", l, wantLBs[l.Name])
		}
	}
	lbp := lbPrices(context.Background(), fp, lbs, keys, io.Discard)
	if lbp["nlb"] != 0.027 || lbPrices(context.Background(), fp, lbs, nil, io.Discard) != nil {
		t.Errorf("lb prices = %v", lbp)
	}
	lb := report.BuildLoadBalancers(lbs, lbp)
	var lo strings.Builder
	renderLoadBalancers(&lo, lb)
	// classic 0.03 + 2 nlb 0.027 = 0.084/h = 61.32/month; 2 unknown kinds unpriced.
	for _, s := range []string{"shop", "5", "61.32", "2 unpriced", "LCU and data processed"} {
		if !strings.Contains(lo.String(), s) {
			t.Errorf("load balancers lack %q:\n%s", s, lo.String())
		}
	}

	prices := report.Prices{CPUHour: 0.03, GiBHour: 0.004}
	r := report.Build(nodes, pods, prices)
	var out strings.Builder
	render(&out, r, prices, priceNodes(context.Background(), nil, nodes, keys, prices, io.Discard), samples, 0, false)
	t.Log("\n" + out.String())
	for _, s := range []string{"Deployment/web", "CronJob/nightly", "250m → 48m", "none → 130Mi"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("report lacks %q", s)
		}
	}

	var js strings.Builder
	if err := writeJSON(&js, export{r, "test", prices, nil, samples, "0s", basis(false), time.Unix(0, 0).UTC(), st, lb, nil, nil, nil, nil, report.SecurityReport{}, nil, nil, nil, nil, nil, nil, nil}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(js.String()), &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"Nodes", "Capacity", "Monthly", "IdleMonthly", "Namespaces", "Workloads", "Recs", "Context", "Prices", "NodePrices", "Samples", "Window", "Basis", "At", "Storage", "LoadBalancers"} {
		if _, ok := doc[k]; !ok {
			t.Errorf("--json lacks %q, which web/src/report.ts reads", k)
		}
	}
}

type fakePricer struct {
	calls map[pricing.Key]int
	fail  string // instance type that errors
}

func (f *fakePricer) EBSMonthly(_ context.Context, _, _ string) (float64, error) { return 0.1, nil }

func (f *fakePricer) EC2Types(_ context.Context, _ string) (map[string]pricing.Type, error) {
	return map[string]pricing.Type{
		"m5.large": {VCPU: 2, MemGiB: 8, Hourly: 0.1}, "c5.large": {VCPU: 2, MemGiB: 4, Hourly: 0.09},
		"t3.medium": {VCPU: 2, MemGiB: 4, Hourly: 0.04}, "m6g.large": {VCPU: 2, MemGiB: 8, Arm: true, Hourly: 0.08},
		"m5.metal": {VCPU: 96, MemGiB: 384, Hourly: 4}, "m7i.metal-24xl": {VCPU: 96, MemGiB: 384, Hourly: 5}, "p3.2xlarge": {VCPU: 8, MemGiB: 61, Hourly: 3},
	}, nil
}

func (f *fakePricer) DataTransferOut(context.Context, string) (float64, error) { return 0.09, nil }

func (f *fakePricer) ELBHourly(_ context.Context, _ string) (map[string]float64, error) {
	return map[string]float64{"classic": 0.03, "nlb": 0.027}, nil
}

func (f *fakePricer) Hourly(_ context.Context, k pricing.Key) (float64, string, error) {
	f.calls[k]++
	if k.Type == f.fail {
		return 0, "", errors.New("boom")
	}
	return 0.2, "fake", nil
}
