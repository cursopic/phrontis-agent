package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/pager"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metrics "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

// listPaged reads a list in pages of 500 so a huge cluster never comes back as one response.
func listPaged[T any](ctx context.Context, list func(context.Context, metav1.ListOptions) (runtime.Object, error), opts metav1.ListOptions) ([]T, error) {
	var items []T
	err := pager.New(pager.ListPageFunc(list)).EachListItem(ctx, opts, func(o runtime.Object) error {
		items = append(items, *any(o).(*T))
		return nil
	})
	return items, err
}

// collect also returns the price key of every node that has one, by node name, the PersistentVolumes and the load balancers.
func collect(ctx context.Context, cs kubernetes.Interface, mc metrics.Interface, window time.Duration) ([]report.Node, []report.Pod, map[string]pricing.Key, []report.Volume, []report.LoadBalancer, []report.PDB, int, error) {
	nodeList, err := listPaged[corev1.Node](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Nodes().List(ctx, o)
	}, metav1.ListOptions{})
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, fmt.Errorf("list nodes: %w", err)
	}
	podList, err := listPaged[corev1.Pod](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Pods("").List(ctx, o)
	}, metav1.ListOptions{FieldSelector: "status.phase=Running"})
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, fmt.Errorf("list pods: %w", err)
	}
	owners, memLim, gitops, err := ownerIndex(ctx, cs, os.Stderr)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, err
	}

	usage, samples := map[string]report.Resources{}, 0
	for deadline := nowFn().Add(window); ; sleepFn(sampleEvery) {
		pm, err := listPaged[metricsv1beta1.PodMetrics](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
			return mc.MetricsV1beta1().PodMetricses("").List(ctx, o)
		}, metav1.ListOptions{})
		if err != nil && samples > 0 {
			fmt.Fprintf(os.Stderr, "phrontis: metrics sample failed, keeping %d sample(s): %v\n", samples, err)
			break
		}
		if err != nil {
			if prom == nil { // with --prometheus the usage comes from Prometheus: no metrics-server is fine
				fmt.Fprintf(os.Stderr, "phrontis: no usage metrics (is metrics-server installed?): %v\n  costing by requests only, no rightsizing\n", err)
			}
			break
		}
		samples++
		for _, m := range pm {
			for _, c := range m.Containers {
				k := m.Namespace + "/" + m.Name + "/" + c.Name
				usage[k] = report.Max(usage[k], report.Resources{MilliCPU: c.Usage.Cpu().MilliValue(), MemBytes: c.Usage.Memory().Value()})
			}
		}
		if !nowFn().Before(deadline) {
			break
		}
	}

	var nodes []report.Node
	keys := map[string]pricing.Key{}
	for _, n := range nodeList {
		if k, ok := pricing.KeyOf(n.Spec.ProviderID, n.Labels); ok {
			keys[n.Name] = pricing.GCPKey(pricing.OCIKey(k, n.Status.Capacity.Cpu().MilliValue(), n.Status.Capacity.Memory().Value()), n.Labels,
				n.Status.Capacity.Cpu().MilliValue(), n.Status.Capacity.Memory().Value(), gpuUnits(n.Status.Capacity))
		}
		nodes = append(nodes, report.Node{Name: n.Name, Capacity: report.Resources{
			MilliCPU: n.Status.Capacity.Cpu().MilliValue(), MemBytes: n.Status.Capacity.Memory().Value()}, Unschedulable: n.Spec.Unschedulable, GPU: gpuUnits(n.Status.Capacity), Labels: report.KeepNodeLabels(n.Labels)})
	}
	var pods []report.Pod
	var podLabels []map[string]string // parallel to podList, to resolve PDB selectors
	for _, p := range podList {
		if p.Spec.NodeName == "" {
			continue
		}
		wl, static := workload(&p, owners)
		rp := report.Pod{Namespace: p.Namespace, Name: p.Name, Workload: wl, Node: p.Spec.NodeName, Static: static, Labels: report.KeepLabels(p.Labels)}
		oom := map[string]bool{}
		for _, s := range slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses) {
			for _, t := range []*corev1.ContainerStateTerminated{s.State.Terminated, s.LastTerminationState.Terminated} {
				oom[s.Name] = oom[s.Name] || t != nil && t.Reason == "OOMKilled"
			}
		}
		var manifest map[string]int64 // its ReplicaSet's, StatefulSet's or DaemonSet's, if any; else Limit stands in
		if c := metav1.GetControllerOf(&p); c != nil {
			manifest = memLim[p.Namespace+"/"+c.Kind+"/"+c.Name]
			rp.GitOps = gitops[p.Namespace+"/"+c.Kind+"/"+c.Name]
		}
		rp.HostNetwork, rp.HostPID, rp.HostIPC = p.Spec.HostNetwork, p.Spec.HostPID, p.Spec.HostIPC
		rp.EvictRead, rp.NoEvict, rp.SafeEvict = true, p.Annotations[report.NoEvictAnnotation] == "false", p.Annotations[report.NoEvictAnnotation] == "true"
		for i, c := range slices.Concat(p.Spec.Containers, sidecars(p.Spec)) {
			u, ok := usage[p.Namespace+"/"+p.Name+"/"+c.Name]
			rp.Containers = append(rp.Containers, report.Container{Name: c.Name, Usage: u, HasUsage: ok, OOMKilled: oom[c.Name],
				Request:          report.Resources{MilliCPU: c.Resources.Requests.Cpu().MilliValue(), MemBytes: c.Resources.Requests.Memory().Value()},
				Limit:            report.Resources{MilliCPU: c.Resources.Limits.Cpu().MilliValue(), MemBytes: c.Resources.Limits.Memory().Value()},
				ManifestMemLimit: manifest[c.Name], GPU: gpuUnits(c.Resources.Requests)})
			rc := &rp.Containers[len(rp.Containers)-1]
			if rc.Sidecar = i >= len(p.Spec.Containers); rc.Sidecar && manifest != nil {
				_, ok := manifest[c.Name]
				rc.Injected = !ok
			}
			posture(rc, p.Spec.SecurityContext, c)
		}
		for _, v := range p.Spec.Volumes {
			rp.HostPath = rp.HostPath || v.HostPath != nil
			rp.EmptyDir = rp.EmptyDir || v.EmptyDir != nil
			if v.PersistentVolumeClaim != nil {
				rp.PVCs = append(rp.PVCs, v.PersistentVolumeClaim.ClaimName)
			}
		}
		pods = append(pods, rp)
		podLabels = append(podLabels, p.Labels)
	}
	pdbs, err := budgets(ctx, cs, pods, podLabels)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, err
	}
	vols, err := volumes(ctx, cs)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, err
	}
	lbs, err := loadBalancers(ctx, cs, podList)
	if err != nil {
		return nil, nil, nil, nil, nil, nil, 0, err
	}
	return nodes, pods, keys, vols, lbs, pdbs, samples, nil
}

// budgets lists the PodDisruptionBudgets and resolves each selector to the workloads of the pods (same namespace) it matches.
// A PDB that matches no collected pod is dropped; one with an empty selector matches every pod of its namespace.
func budgets(ctx context.Context, cs kubernetes.Interface, pods []report.Pod, labels []map[string]string) ([]report.PDB, error) {
	list, err := cs.PolicyV1().PodDisruptionBudgets("").List(ctx, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		return nil, nil // older ClusterRole without PDB access: every workload is judged "no PDB", which is the safe answer
	}
	if err != nil {
		return nil, fmt.Errorf("list poddisruptionbudgets: %w", err)
	}
	var out []report.PDB
	for _, b := range list.Items {
		sel, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
		if err != nil {
			continue // an invalid selector protects nothing
		}
		pdb := report.PDB{Namespace: b.Namespace, Name: b.Name, Strict: b.Status.ExpectedPods > 0 && b.Status.DisruptionsAllowed == 0}
		for i, p := range pods {
			if p.Namespace == b.Namespace && sel.Matches(k8slabels.Set(labels[i])) && !slices.Contains(pdb.Workloads, p.Workload) {
				pdb.Workloads = append(pdb.Workloads, p.Workload)
			}
		}
		if len(pdb.Workloads) > 0 {
			out = append(out, pdb)
		}
	}
	return out, nil
}

// listLimitRanges reads each namespace's LimitRange items so a recommendation can say that its size would be rejected.
// Forbidden (an older ClusterRole) or any other failure only drops the notes, with one warning.
func listLimitRanges(ctx context.Context, cs kubernetes.Interface, warn io.Writer) map[string][]corev1.LimitRangeItem {
	list, err := cs.CoreV1().LimitRanges("").List(ctx, metav1.ListOptions{})
	if err != nil {
		fmt.Fprintf(warn, "phrontis: cannot list LimitRanges (%v); recommendations are not checked against them\n", err)
		return nil
	}
	out := map[string][]corev1.LimitRangeItem{}
	for _, l := range list.Items {
		out[l.Namespace] = append(out[l.Namespace], l.Spec.Limits...)
	}
	return out
}

// listQuotas reads each namespace's ResourceQuotas so a recommendation can be capped to the room they leave (spec 056).
// Forbidden (an older ClusterRole) or any other failure only drops the cap, with one warning.
func listQuotas(ctx context.Context, cs kubernetes.Interface, warn io.Writer) []report.Quota {
	list, err := cs.CoreV1().ResourceQuotas("").List(ctx, metav1.ListOptions{})
	if err != nil {
		fmt.Fprintf(warn, "phrontis: cannot list ResourceQuotas (%v); recommendations are not capped to them\n", err)
		return nil
	}
	var out []report.Quota
	for _, q := range list.Items {
		x := report.Quota{Namespace: q.Namespace, Name: q.Name, Scoped: len(q.Spec.Scopes) > 0 || q.Spec.ScopeSelector != nil,
			Hard: map[string]resource.Quantity{}, Used: map[string]resource.Quantity{}}
		hard := q.Status.Hard
		if len(hard) == 0 { // a fresh quota has no status yet
			hard = q.Spec.Hard
		}
		for k, v := range hard {
			x.Hard[string(k)] = v
		}
		for k, v := range q.Status.Used {
			x.Used[string(k)] = v
		}
		out = append(out, x)
	}
	return out
}

// listHPAs reads the HorizontalPodAutoscalers so recommendations can say which workloads an HPA scales.
// Forbidden (an older ClusterRole) or any other failure only drops the marks, with one warning.
func listHPAs(ctx context.Context, cs kubernetes.Interface, warn io.Writer) []report.HPA {
	list, err := cs.AutoscalingV2().HorizontalPodAutoscalers("").List(ctx, metav1.ListOptions{})
	if err != nil {
		fmt.Fprintf(warn, "phrontis: cannot list HorizontalPodAutoscalers (%v); recommendations carry no HPA marks\n", err)
		return nil
	}
	var out []report.HPA
	for _, h := range list.Items {
		a := report.HPA{Namespace: h.Namespace, Name: h.Name, Target: h.Spec.ScaleTargetRef.Kind + "/" + h.Spec.ScaleTargetRef.Name}
		for _, m := range h.Spec.Metrics {
			var n corev1.ResourceName
			switch {
			case m.Resource != nil:
				n = m.Resource.Name
			case m.ContainerResource != nil:
				n = m.ContainerResource.Name
			}
			if (n == corev1.ResourceCPU || n == corev1.ResourceMemory) && !slices.Contains(a.Resources, string(n)) {
				a.Resources = append(a.Resources, string(n))
			}
			if u := utilization(m); u > 0 {
				c := ""
				if m.ContainerResource != nil {
					c = m.ContainerResource.Container
				}
				// A ContainerResource target is the more specific one: it wins over a pod-wide Resource target.
				if n == corev1.ResourceCPU && (c != "" || a.CPUContainer == "") {
					a.CPUTarget, a.CPUContainer = u, c
				} else if n == corev1.ResourceMemory && (c != "" || a.MemContainer == "") {
					a.MemTarget, a.MemContainer = u, c
				}
			}
		}
		a.MinReplicas = 1 // the API default
		if h.Spec.MinReplicas != nil {
			a.MinReplicas = int(*h.Spec.MinReplicas)
		}
		a.Replicas, a.MaxReplicas = int(h.Status.CurrentReplicas), int(h.Spec.MaxReplicas)
		out = append(out, a)
	}
	return out
}

// utilization is the averageUtilization percent of a Resource or ContainerResource metric; 0 for an averageValue target.
func utilization(m autoscalingv2.MetricSpec) int {
	var t autoscalingv2.MetricTarget
	switch {
	case m.Resource != nil:
		t = m.Resource.Target
	case m.ContainerResource != nil:
		t = m.ContainerResource.Target
	}
	if t.AverageUtilization == nil {
		return 0
	}
	return int(*t.AverageUtilization)
}

const ebsDriver = "ebs.csi.aws.com"

// volumes lists the PersistentVolumes. An EBS CSI volume's type is its StorageClass's "type" parameter, or gp3 when the
// class sets none (the driver's default); a missing class leaves the type empty. The in-tree awsElasticBlockStore driver is gone from Kubernetes.
func volumes(ctx context.Context, cs kubernetes.Interface) ([]report.Volume, error) {
	pvs, err := cs.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list persistentvolumes: %w", err)
	}
	scs, err := cs.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list storageclasses: %w", err)
	}
	classes := map[string]map[string]string{}
	for _, c := range scs.Items {
		classes[c.Name] = c.Parameters
	}
	var out []report.Volume
	for _, pv := range pvs.Items {
		v := report.Volume{Name: pv.Name, Bytes: pv.Spec.Capacity.Storage().Value(), Class: pv.Spec.StorageClassName, Created: pv.CreationTimestamp.Time}
		if c := pv.Spec.ClaimRef; c != nil && pv.Status.Phase == corev1.VolumeBound {
			v.Namespace, v.Claim = c.Namespace, c.Name
		}
		if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == ebsDriver {
			if params, ok := classes[pv.Spec.StorageClassName]; ok {
				if v.Type = params["type"]; v.Type == "" {
					v.Type = "gp3"
				}
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// loadBalancers lists Services of type LoadBalancer that have an ingress (a pending one bills nothing yet).
// Kind follows the Kubernetes/EKS docs: a loadBalancerClass of service.k8s.aws/nlb or eks.amazonaws.com/nlb is an NLB, any other
// class belongs to another controller (unknown). With no class, the service.beta.kubernetes.io/aws-load-balancer-type
// annotation decides: nlb, external and nlb-ip are NLB; absent is the AWS cloud provider's Classic default; else unknown.
// S88: HasSelector and Ready say how many Ready pods of the namespace the Service selector matches (pods is the Running list).
func loadBalancers(ctx context.Context, cs kubernetes.Interface, pods []corev1.Pod) ([]report.LoadBalancer, error) {
	svcs, err := cs.CoreV1().Services("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list services: %w", err)
	}
	var out []report.LoadBalancer
	for _, s := range svcs.Items {
		if s.Spec.Type == corev1.ServiceTypeLoadBalancer && len(s.Status.LoadBalancer.Ingress) > 0 {
			lb := report.LoadBalancer{Name: s.Name, Namespace: s.Namespace, Kind: lbKind(s), HasSelector: len(s.Spec.Selector) > 0}
			if lb.HasSelector {
				sel := k8slabels.SelectorFromSet(s.Spec.Selector)
				for _, p := range pods {
					if p.Namespace == s.Namespace && podReady(p) && sel.Matches(k8slabels.Set(p.Labels)) {
						lb.Ready++
					}
				}
			}
			out = append(out, lb)
		}
	}
	return out, nil
}

func podReady(p corev1.Pod) bool {
	if p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func lbKind(s corev1.Service) string {
	if s.Spec.LoadBalancerClass != nil && *s.Spec.LoadBalancerClass != "" {
		if c := *s.Spec.LoadBalancerClass; c == "service.k8s.aws/nlb" || c == "eks.amazonaws.com/nlb" {
			return "nlb"
		}
		return "unknown"
	}
	switch t, ok := s.Annotations["service.beta.kubernetes.io/aws-load-balancer-type"]; {
	case !ok:
		return "classic"
	case t == "nlb" || t == "external" || t == "nlb-ip":
		return "nlb"
	}
	return "unknown"
}

// sidecars are the native sidecars of s: init containers that run as long as the pod (spec 031).
func sidecars(s corev1.PodSpec) (out []corev1.Container) {
	for _, c := range s.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			out = append(out, c)
		}
	}
	return out
}

var deploymentsForbidden sync.Once

// ownerIndex maps "ns/ReplicaSet/x" and "ns/Job/x" to their controller, so pods roll up to a Deployment or CronJob.
// memLim maps "ns/Kind/x" of each ReplicaSet, StatefulSet and DaemonSet to its template's memory limit per container: the
// manifest's, which the webhook may have raised in the pod but caps memory by (report.MemCap). A container the template
// sets none for has its namespace's LimitRange default: the API sets it before the webhook sees the pod (#147).
// An older ClusterRole without StatefulSets, DaemonSets or LimitRanges leaves those out, and the pod's Limit stands in.
func ownerIndex(ctx context.Context, cs kubernetes.Interface, warn io.Writer) (idx map[string]string, memLim map[string]map[string]int64, gitops map[string]string, err error) {
	idx, memLim, gitops = map[string]string{}, map[string]map[string]int64{}, map[string]string{}
	lrs, err := cs.CoreV1().LimitRanges("").List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsForbidden(err) {
		return nil, nil, nil, fmt.Errorf("list limitranges: %w", err)
	}
	def := map[string]int64{} // the largest of several: the API picks any, so the cap is never stricter than the webhook's
	for _, lr := range lrs.Items {
		for _, it := range lr.Spec.Limits {
			if it.Type == corev1.LimitTypeContainer {
				def[lr.Namespace] = max(def[lr.Namespace], it.Default.Memory().Value())
			}
		}
	}
	tmpl := func(ns, kind, name string, m metav1.ObjectMeta, t corev1.PodTemplateSpec) {
		k := ns + "/" + kind + "/" + name
		if g := report.GitOpsOf(m.Labels, m.Annotations, t.Labels, t.Annotations); g != "" {
			gitops[k] = g
		}
		memLim[k] = map[string]int64{}
		for _, c := range slices.Concat(t.Spec.Containers, sidecars(t.Spec)) {
			memLim[k][c.Name] = cmp.Or(c.Resources.Limits.Memory().Value(), def[ns])
		}
	}
	// Flux and Argo CD mark the Deployment itself, not its pod template. Only the GitOps kind is kept; Forbidden (a chart
	// from before S106) leaves GitOps to the other sources, with one warning.
	deps, err := listPaged[appsv1.Deployment](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.AppsV1().Deployments("").List(ctx, o)
	}, metav1.ListOptions{})
	if apierrors.IsForbidden(err) {
		deploymentsForbidden.Do(func() {
			fmt.Fprintf(warn, "phrontis: cannot list Deployments (%v); Flux-managed Deployments will not carry the GitOps note\n", err)
		})
	} else if err != nil {
		return nil, nil, nil, fmt.Errorf("list deployments: %w", err)
	}
	depGitOps := map[string]string{}
	for _, d := range deps {
		if g := report.GitOpsOf(d.Labels, d.Annotations); g != "" && d.UID != "" {
			depGitOps[string(d.UID)] = g // keyed by UID: a recreated Deployment with the same name never lends its value to an old ReplicaSet
			gitops[d.Namespace+"/Deployment/"+d.Name] = g
		}
	}
	rss, err := cs.AppsV1().ReplicaSets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list replicasets: %w", err)
	}
	for _, o := range rss.Items {
		k := o.Namespace + "/ReplicaSet/" + o.Name
		c := metav1.GetControllerOf(&o)
		if c != nil {
			idx[k] = c.Kind + "/" + c.Name
		}
		tmpl(o.Namespace, "ReplicaSet", o.Name, o.ObjectMeta, o.Spec.Template)
		if c != nil && c.Kind == "Deployment" && gitops[k] == "" && c.UID != "" && depGitOps[string(c.UID)] != "" {
			gitops[k] = depGitOps[string(c.UID)]
		}
	}
	sts, err := cs.AppsV1().StatefulSets("").List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsForbidden(err) {
		return nil, nil, nil, fmt.Errorf("list statefulsets: %w", err)
	}
	for _, o := range sts.Items {
		tmpl(o.Namespace, "StatefulSet", o.Name, o.ObjectMeta, o.Spec.Template)
	}
	dss, err := cs.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{})
	if err != nil && !apierrors.IsForbidden(err) {
		return nil, nil, nil, fmt.Errorf("list daemonsets: %w", err)
	}
	for _, o := range dss.Items {
		tmpl(o.Namespace, "DaemonSet", o.Name, o.ObjectMeta, o.Spec.Template)
	}
	jobs, err := cs.BatchV1().Jobs("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("list jobs: %w", err)
	}
	for _, o := range jobs.Items {
		if c := metav1.GetControllerOf(&o); c != nil {
			idx[o.Namespace+"/Job/"+o.Name] = c.Kind + "/" + c.Name
		}
	}
	return idx, memLim, gitops, nil
}

// workload names the pod's top controller; static is true for mirror pods (kubelet manifests, owned by the Node).
func workload(p *corev1.Pod, owners map[string]string) (name string, static bool) {
	c := metav1.GetControllerOf(p)
	if c == nil || c.Kind == "Node" {
		return "Pod/" + p.Name, c != nil
	}
	self := c.Kind + "/" + c.Name
	if up, ok := owners[p.Namespace+"/"+self]; ok {
		return up, false
	}
	return self, false
}

// deriveFamily gives each GPU node the median per-vCPU and per-GiB rates of the cloud-priced non-GPU nodes of the same cloud and
// region, so its CPU and memory are priced like the cluster's other nodes and the GPUs get the rest (spec 044). No such node: Family stays nil.
func deriveFamily(nodes []report.Node, keys map[string]pricing.Key) {
	type where struct{ provider, region string }
	cpu, mem := map[where][]float64{}, map[where][]float64{}
	for _, n := range nodes {
		if k, ok := keys[n.Name]; ok && n.GPU == 0 && n.Prices != (report.Prices{}) {
			w := where{k.Provider, k.Region}
			cpu[w], mem[w] = append(cpu[w], n.Prices.CPUHour), append(mem[w], n.Prices.GiBHour)
		}
	}
	median := func(x []float64) float64 {
		slices.Sort(x)
		return (x[(len(x)-1)/2] + x[len(x)/2]) / 2
	}
	for i := range nodes {
		n := &nodes[i]
		if k, ok := keys[n.Name]; ok && n.GPU > 0 {
			if w := (where{k.Provider, k.Region}); len(cpu[w]) > 0 {
				n.Family, n.FamilyDerived = &report.Prices{CPUHour: median(cpu[w]), GiBHour: median(mem[w])}, true
			}
		}
	}
}

// gpuUnits counts the GPU units a node declares or a container requests: nvidia.com/gpu, amd.com/gpu and every nvidia.com/mig-*
// slice, as declared (spec 044). Read-only: capacity and requests were already in the lists the agent reads.
func gpuUnits(rl corev1.ResourceList) (n int64) {
	for name, q := range rl {
		if s := string(name); s == "nvidia.com/gpu" || s == "amd.com/gpu" || strings.HasPrefix(s, "nvidia.com/mig-") {
			n += q.Value()
		}
	}
	return n
}

func basis(windowed bool) string {
	if windowed {
		return "p95 CPU, peak memory"
	}
	return "peak"
}
