package cli

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"github.com/cursopic/phrontis/internal/report"
)

func testNode() *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
		corev1.ResourceCPU: resource.MustParse("4"), corev1.ResourceMemory: resource.MustParse("8Gi")}}}
}

func TestCollectNoMetricsServer(t *testing.T) {
	cs := fake.NewClientset(testNode(), pod("web-0", "StatefulSet", "web", "n1", "250m"))
	mc := &metricsfake.Clientset{}
	mc.AddReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the server could not find the requested resource")
	})
	nodes, pods, _, _, _, _, samples, err := collect(context.Background(), cs, mc, 0)
	if err != nil || samples != 0 || len(pods) != 1 {
		t.Fatalf("err=%v samples=%d pods=%+v", err, samples, pods)
	}
	if c := pods[0].Containers[0]; c.HasUsage || c.Request.MilliCPU != 250 {
		t.Fatalf("container = %+v, want requests only", c)
	}
	r := report.Build(nodes, pods, report.Prices{CPUHour: 0.03, GiBHour: 0.004})
	if len(r.Recs) != 0 {
		t.Errorf("recs without metrics: %+v", r.Recs)
	}
}

func TestCollectWindowTakesMax(t *testing.T) {
	cs := fake.NewClientset(testNode(), pod("web-0", "StatefulSet", "web", "n1", "250m"))
	cpu := []string{"40m", "90m", "20m", "30m"} // one per 30 s sample over a 90 s window
	calls := 0
	mc := &metricsfake.Clientset{}
	mc.AddReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		u := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu[min(calls, len(cpu)-1)]), corev1.ResourceMemory: resource.MustParse("100Mi")}
		calls++
		return true, &metricsv1beta1.PodMetricsList{Items: []metricsv1beta1.PodMetrics{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-0"},
			Containers: []metricsv1beta1.ContainerMetrics{{Name: "app", Usage: u}}}}}, nil
	})
	clock, slept := time.Unix(0, 0), time.Duration(0)
	nowFn = func() time.Time { return clock }
	sleepFn = func(d time.Duration) { clock = clock.Add(d); slept += d }
	t.Cleanup(func() { nowFn, sleepFn = time.Now, time.Sleep })

	_, pods, _, _, _, _, samples, err := collect(context.Background(), cs, mc, 90*time.Second)
	if err != nil || samples != 4 || slept != 90*time.Second {
		t.Fatalf("err=%v samples=%d slept=%v", err, samples, slept)
	}
	if c := pods[0].Containers[0]; !c.HasUsage || c.Usage.MilliCPU != 90 || c.Usage.MemBytes != 100<<20 {
		t.Errorf("usage = %+v, want max 90m", c.Usage)
	}
}

// An older ClusterRole without PDB, StatefulSet, DaemonSet or LimitRange access must not break the report: PDBs are just
// absent, and the pod's own limit stands in for the manifest's.
func TestCollectPDBForbidden(t *testing.T) {
	cs := fake.NewClientset(testNode(), pod("web-0", "StatefulSet", "web", "n1", "250m"))
	for _, res := range []string{"poddisruptionbudgets", "statefulsets", "daemonsets", "limitranges"} {
		cs.PrependReactor("list", res, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: res}, "", errors.New("rbac"))
		})
	}
	_, pods, _, _, _, pdbs, _, err := collect(context.Background(), cs, &metricsfake.Clientset{}, 0)
	if err != nil || len(pods) != 1 || pdbs != nil {
		t.Fatalf("err=%v pods=%d pdbs=%+v", err, len(pods), pdbs)
	}
}

func TestListHPAs(t *testing.T) {
	h := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "web"},
			Metrics: []autoscalingv2.MetricSpec{{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU}},
				{Type: autoscalingv2.PodsMetricSourceType}}}}
	var warn strings.Builder
	got := listHPAs(context.Background(), fake.NewClientset(h), &warn)
	want := []report.HPA{{Namespace: "shop", Name: "web", Target: "Deployment/web", Resources: []string{"cpu"}, MinReplicas: 1}}
	if !reflect.DeepEqual(got, want) || warn.Len() > 0 {
		t.Fatalf("got %+v warn %q", got, warn.String())
	}
	// Spec 020: Resource and ContainerResource utilization targets, min and current replicas; averageValue is no target.
	util := func(n corev1.ResourceName, u int32) autoscalingv2.MetricTarget {
		return autoscalingv2.MetricTarget{Type: autoscalingv2.UtilizationMetricType, AverageUtilization: &u}
	}
	min := int32(2)
	h2 := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "api"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: "api"}, MinReplicas: &min, MaxReplicas: 6,
			Metrics: []autoscalingv2.MetricSpec{
				{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{Name: corev1.ResourceCPU, Container: "app", Target: util(corev1.ResourceCPU, 50)}},
				{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceMemory, Target: autoscalingv2.MetricTarget{Type: autoscalingv2.AverageValueMetricType}}}}},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentReplicas: 6}}
	got = listHPAs(context.Background(), fake.NewClientset(h2), &warn)
	want = []report.HPA{{Namespace: "shop", Name: "api", Target: "Deployment/api", Resources: []string{"cpu", "memory"}, CPUTarget: 50, CPUContainer: "app", MinReplicas: 2, Replicas: 6, MaxReplicas: 6}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("targets: got %+v", got)
	}
	// Both a Resource and a ContainerResource CPU target: the container one wins, whatever the order.
	for _, order := range []bool{false, true} {
		ms := []autoscalingv2.MetricSpec{
			{Type: autoscalingv2.ContainerResourceMetricSourceType, ContainerResource: &autoscalingv2.ContainerResourceMetricSource{Name: corev1.ResourceCPU, Container: "app", Target: util(corev1.ResourceCPU, 40)}},
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{Name: corev1.ResourceCPU, Target: util(corev1.ResourceCPU, 55)}}}
		if order {
			ms[0], ms[1] = ms[1], ms[0]
		}
		h3 := h2.DeepCopy()
		h3.Name, h3.Spec.Metrics = "both", ms
		if got := listHPAs(context.Background(), fake.NewClientset(h3), &warn); len(got) != 1 || got[0].CPUTarget != 40 || got[0].CPUContainer != "app" {
			t.Fatalf("both metrics (swapped=%v): %+v", order, got)
		}
	}
	cs := fake.NewClientset()
	cs.PrependReactor("list", "horizontalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "horizontalpodautoscalers"}, "", errors.New("rbac"))
	})
	warn.Reset()
	if got := listHPAs(context.Background(), cs, &warn); got != nil || strings.Count(warn.String(), "\n") != 1 {
		t.Fatalf("forbidden: got %+v warn %q", got, warn.String())
	}
}

func TestListLimitRanges(t *testing.T) {
	lr := &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "l"}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
		{Type: corev1.LimitTypeContainer, Min: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}}}}}
	var warn strings.Builder
	got := listLimitRanges(context.Background(), fake.NewClientset(lr), &warn)
	if len(got["shop"]) != 1 || warn.Len() > 0 {
		t.Fatalf("got %+v warn %q", got, warn.String())
	}
	// The whole path: a 1Gi container that uses 10Mi is sized to 32Mi, below the 128Mi minimum.
	s := snapshot{nodes: []report.Node{{Name: "n1", Capacity: report.Resources{MilliCPU: 1000, MemBytes: 4 << 30}}}, limitRanges: got,
		pods: []report.Pod{{Namespace: "shop", Name: "web-1", Workload: "Deployment/web", Node: "n1", Containers: []report.Container{
			{Name: "app", Request: report.Resources{MilliCPU: 100, MemBytes: 1 << 30}, HasUsage: true, Usage: report.Resources{MilliCPU: 80, MemBytes: 10 << 20}}}}}}
	e := assemble(context.Background(), s, report.Prices{CPUHour: 1, GiBHour: 1}, nil, io.Discard, time.Now())
	if len(e.Recs) != 1 || note(e.Recs[0]) != "the namespace's LimitRange rejects this size" {
		t.Fatalf("recs %+v", e.Recs)
	}
	cs := fake.NewClientset()
	cs.PrependReactor("list", "limitranges", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "limitranges"}, "", errors.New("rbac"))
	})
	if got := listLimitRanges(context.Background(), cs, &warn); got != nil || strings.Count(warn.String(), "\n") != 1 {
		t.Fatalf("forbidden: got %+v warn %q", got, warn.String())
	}
}

func TestListQuotas(t *testing.T) {
	rl := func(c string) corev1.ResourceList {
		return corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(c)}
	}
	fresh := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "fresh"}, Spec: corev1.ResourceQuotaSpec{Hard: rl("4")}}
	live := &corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "live"}, Spec: corev1.ResourceQuotaSpec{Scopes: []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeBestEffort}},
		Status: corev1.ResourceQuotaStatus{Hard: rl("8"), Used: rl("1")}}
	var warn strings.Builder
	got := listQuotas(context.Background(), fake.NewClientset(fresh, live), &warn)
	if len(got) != 2 || warn.Len() > 0 {
		t.Fatalf("got %+v warn %q", got, warn.String())
	}
	for _, g := range got {
		c := g.Hard["cpu"]
		if g.Name == "fresh" && (c.Cmp(resource.MustParse("4")) != 0 || g.Scoped || len(g.Used) != 0) || g.Name == "live" && (c.Cmp(resource.MustParse("8")) != 0 || !g.Scoped) {
			t.Errorf("%+v", g)
		}
	}
	cs := fake.NewClientset()
	cs.PrependReactor("list", "resourcequotas", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "resourcequotas"}, "", errors.New("rbac"))
	})
	if got := listQuotas(context.Background(), cs, &warn); got != nil || strings.Count(warn.String(), "\n") != 1 {
		t.Fatalf("forbidden: got %+v warn %q", got, warn.String())
	}
}

func TestNoteHPA(t *testing.T) {
	if got := note(report.Rec{HPA: &report.HPARef{Name: "web", Resources: []string{"cpu", "memory"}}}); got != "HPA: web (cpu, memory)" {
		t.Fatal(got)
	}
	adv := report.HPARef{Name: "api", Advice: []report.TargetAdvice{{Resource: "cpu", From: 50, Saving: 120}}}
	if got := note(report.Rec{HPA: &adv}); got != "Raise HPA api CPU target 50% → 70%: saves ~$120/mo" {
		t.Fatal(got)
	}
}

// #147: the manifest's 512Mi comes from a StatefulSet's or a DaemonSet's template, or from the LimitRange default the API
// gives a container whose template sets none. The webhook raised the pod to 1Gi and it was OOM-killed there; the dry-run
// row shows the 1Gi the webhook writes for the next pod, not 1332Mi, as #145 did for ReplicaSets.
func TestDryRunCapBeyondReplicaSets(t *testing.T) {
	tmpl := func(lim string) (t corev1.PodTemplateSpec) {
		t.Spec.Containers = []corev1.Container{{Name: "app"}}
		if lim != "" {
			t.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(lim)}
		}
		return t
	}
	om := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "shop", Name: name} }
	objs := []runtime.Object{testNode(),
		&appsv1.StatefulSet{ObjectMeta: om("db"), Spec: appsv1.StatefulSetSpec{Template: tmpl("512Mi")}},
		&appsv1.DaemonSet{ObjectMeta: om("logs"), Spec: appsv1.DaemonSetSpec{Template: tmpl("512Mi")}},
		&appsv1.ReplicaSet{ObjectMeta: om("web-1"), Spec: appsv1.ReplicaSetSpec{Template: tmpl("")}},
		&corev1.LimitRange{ObjectMeta: om("defaults"), Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypeContainer, Default: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}}}}},
	}
	var usage []metricsv1beta1.PodMetrics
	for _, o := range [][2]string{{"StatefulSet", "db"}, {"DaemonSet", "logs"}, {"ReplicaSet", "web-1"}} {
		p := pod(o[1]+"-x", o[0], o[1], "n1", "500m")
		p.Spec.Containers[0].Resources = corev1.ResourceRequirements{ // raised by the webhook
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("1Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")}}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app",
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}}}
		objs = append(objs, p)
		usage = append(usage, metricsv1beta1.PodMetrics{ObjectMeta: om(p.Name), Containers: []metricsv1beta1.ContainerMetrics{{Name: "app",
			Usage: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("1Gi")}}}})
	}
	mc := &metricsfake.Clientset{}
	mc.AddReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &metricsv1beta1.PodMetricsList{Items: usage}, nil
	})
	_, pods, _, _, _, _, _, err := collect(context.Background(), fake.NewClientset(objs...), mc, 0)
	if err != nil {
		t.Fatal(err)
	}
	rep := report.Build(nil, pods, report.Prices{GiBHour: 1})
	if len(rep.Recs) != 3 || len(rep.Sizes) != 3 {
		t.Fatalf("recs %+v sizes %+v", rep.Recs, rep.Sizes)
	}
	sizes := map[string]report.Resources{}
	for _, s := range rep.Sizes {
		sizes[s.Workload] = s.Requests
	}
	for _, x := range rep.Recs { // the next pod starts from the manifest: 500m/256Mi, limited to 1/512Mi; the webhook caps it at 1Gi too (internal/autoscale)
		if x.Recommended.MemBytes != 1<<30 {
			t.Errorf("%s: dry-run %dMi, want 1024Mi", x.Workload, x.Recommended.MemBytes>>20)
		}
	}
}

// P36e: several LimitRanges in one namespace, the larger default listed first: the cap uses the largest, not the last.
func TestOwnerIndexLargestLimitRangeDefault(t *testing.T) {
	lr := func(name, mem string) *corev1.LimitRange {
		return &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: name}, Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{
			{Type: corev1.LimitTypeContainer, Default: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(mem)}}}}}
	}
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "web-1"}}
	rs.Spec.Template.Spec.Containers = []corev1.Container{{Name: "app"}}
	cs := fake.NewClientset(lr("a-big", "1Gi"), lr("b-small", "256Mi"), rs) // fake lists sorted by name: big first
	_, memLim, _, err := ownerIndex(context.Background(), cs, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := memLim["shop/ReplicaSet/web-1"]["app"]; got != 1<<30 {
		t.Errorf("manifest limit = %d, want 1Gi (the largest default)", got)
	}
}

// P36e: a read error other than Forbidden on StatefulSets, DaemonSets or LimitRanges is returned and no sample is sent.
func TestCollectReadErrorsAreReturned(t *testing.T) {
	for _, res := range []string{"statefulsets", "daemonsets", "limitranges"} {
		t.Run(res, func(t *testing.T) {
			cs := fake.NewClientset(testNode(), pod("p", "ReplicaSet", "rs", "n1", "100m"))
			cs.PrependReactor("list", res, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewInternalError(errors.New("etcd down"))
			})
			_, pods, _, _, _, _, _, err := collect(context.Background(), cs, &metricsfake.Clientset{}, 0)
			if err == nil || !strings.Contains(err.Error(), "list "+res) || pods != nil {
				t.Errorf("err=%v pods=%v; want a list %s error and no pods", err, pods, res)
			}
		})
	}
}

// podPages serves 5 pods as pages of 2 through Continue tokens; failAt (page index, -1 = never) returns an error.
func podPages(t *testing.T, failAt int, calls *int) *fake.Clientset {
	cs := fake.NewClientset()
	cs.PrependReactor("list", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		o := a.(k8stesting.ListActionImpl).ListOptions
		if o.FieldSelector != "status.phase=Running" || o.Limit != 500 {
			t.Errorf("selector %q limit %d", o.FieldSelector, o.Limit)
		}
		page := 0
		if o.Continue != "" {
			page = int(o.Continue[0] - '0')
		}
		*calls++
		if page == failAt {
			return true, nil, errors.New("boom")
		}
		l := &corev1.PodList{}
		for i := page * 2; i < min(page*2+2, 5); i++ {
			l.Items = append(l.Items, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: string(rune('a' + i))}})
		}
		if page < 2 {
			l.Continue = string(rune('0' + page + 1))
		}
		return true, l, nil
	})
	return cs
}

func TestListPagedReadsAllPages(t *testing.T) {
	calls := 0
	cs := podPages(t, -1, &calls)
	pl, err := listPaged[corev1.Pod](context.Background(), func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Pods("").List(ctx, o)
	}, metav1.ListOptions{FieldSelector: "status.phase=Running"})
	if err != nil || len(pl) != 5 || calls != 3 {
		t.Fatalf("calls %d err %v pods %d", calls, err, len(pl))
	}
}

func TestListPagedErrorMidway(t *testing.T) {
	calls := 0
	cs := podPages(t, 1, &calls)
	_, err := listPaged[corev1.Pod](context.Background(), func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Pods("").List(ctx, o)
	}, metav1.ListOptions{FieldSelector: "status.phase=Running"})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err %v", err)
	}
}
