// Package report turns a cluster snapshot into monthly cost and rightsizing figures.
// It is pure (no Kubernetes client) so the math is unit-tested directly.
package report

import (
	"cmp"
	"math"
	"slices"
	"time"
)

const (
	HoursPerMonth = 730
	cpuHeadroom   = 1.2
	memHeadroom   = 1.3 // memory gets more: running out is an OOM kill, not throttling
	minMilliCPU   = 10
	minMemBytes   = 32 << 20
	material      = 0.2 // skip changes smaller than 20% of the current request
	throttleAt    = 0.9 // CPU usage this close to the limit means the container is being throttled
)

// Prices are flat rates per vCPU-hour and per GiB-hour.
type Prices struct{ CPUHour, GiBHour float64 }

type Resources struct{ MilliCPU, MemBytes int64 }

func (p Prices) plus(q Prices) Prices { return Prices{p.CPUHour + q.CPUHour, p.GiBHour + q.GiBHour} }

// Split turns a whole-node hourly price into per-vCPU and per-GiB rates, keeping ref's CPU:GiB price ratio,
// so that Split(h, c, ref).Monthly(c) == h*HoursPerMonth. It returns the zero Prices when it cannot.
func Split(hourly float64, c Resources, ref Prices) Prices {
	den := float64(c.MilliCPU)/1000*ref.CPUHour + float64(c.MemBytes)/(1<<30)*ref.GiBHour
	if hourly <= 0 || den <= 0 {
		return Prices{}
	}
	k := hourly / den
	return Prices{ref.CPUHour * k, ref.GiBHour * k}
}

func (p Prices) Monthly(r Resources) float64 {
	return (float64(r.MilliCPU)/1000*p.CPUHour + float64(r.MemBytes)/(1<<30)*p.GiBHour) * HoursPerMonth
}

func Max(a, b Resources) Resources {
	return Resources{max(a.MilliCPU, b.MilliCPU), max(a.MemBytes, b.MemBytes)}
}
func add(a, b Resources) Resources {
	return Resources{a.MilliCPU + b.MilliCPU, a.MemBytes + b.MemBytes}
}

// excess is how far a exceeds b, per resource, floored at 0.
func excess(a, b Resources) Resources {
	return Resources{max(a.MilliCPU-b.MilliCPU, 0), max(a.MemBytes-b.MemBytes, 0)}
}

// share fits one resource of a node: requests are paid first, usage above requests (burst) shares what is left pro rata.
// It returns the factors applied to requests and to bursts, so that req*fr + burst*fb = min(req+burst, capacity).
func share(capacity, req, burst int64) (fr, fb float64) {
	switch {
	case req > capacity: // only with a stale snapshot: the scheduler keeps requests within the node
		return float64(capacity) / float64(req), 0
	case burst > capacity-req:
		return 1, float64(capacity-req) / float64(burst)
	}
	return 1, 1
}

type Node struct {
	Name     string
	Capacity Resources
	Prices   Prices // zero: use the fallback passed to Build

	Unschedulable bool // cordoned: takes no new pods

	// The node's labels that tell who manages it (NodeModeLabels, spec 035); absent from older agents and on nodes without them.
	Labels map[string]string `json:",omitempty"`

	// GPU units the node declares (nvidia.com/gpu, amd.com/gpu, nvidia.com/mig-* summed; no fractions guessed); absent from older agents (spec 044).
	GPU int64 `json:",omitempty"`
	// Family: per-unit CPU and memory rates for a GPU node, set at report time (cli.deriveFamily: the median of the cluster's
	// priced non-GPU nodes of the same cloud and region). nil: none known, the whole price is on the GPUs. Not part of a sample.
	Family *Prices `json:"-"`
	// FamilyDerived: Family is borrowed from other nodes, not the node's own, so its GPU price is always an estimate.
	FamilyDerived bool `json:"-"`
}

type Container struct {
	Name              string
	Request, Limit    Resources // a zero Limit field means no limit
	GPU               int64     `json:",omitempty"` // GPU units requested (see Node.GPU); absent from older agents
	Usage             Resources // highest sample seen (Window: p95 CPU, peak memory)
	HasUsage          bool      // false when metrics-server had no sample for it
	OOMKilled         bool      // its last restart was an OOM kill
	CPUAvg, CPUPeak   int64     `json:"-"` // Window: mean and highest CPU of the workload's container over CPUN samples (S27)
	CPUN              int       `json:"-"` // 0 outside a Window
	CPUFirst, CPULast time.Time `json:"-"` // Window: times of the first and last sample that had usage for it
	OOMFloor          int64     `json:"-"` // Window: OOMFloor of the request and limit it was killed with; 0: of Request and Limit
	// The memory limit in its ReplicaSet's, StatefulSet's or DaemonSet's pod template, or the LimitRange default: the webhook
	// may have raised Limit, but caps memory by this one (MemCap). 0: none, or not read (another owner kind, an older
	// agent), and Limit stands in.
	ManifestMemLimit int64 `json:",omitempty"`
	Sidecar          bool  `json:",omitempty"` // a native sidecar: an init container with restartPolicy Always (spec 031)
	Injected         bool  `json:",omitempty"` // a sidecar its owner's pod template, which was read, does not have
	// Security posture (spec 023); absent from older agents, which is why Image == "" means "not read".
	Image        string   `json:",omitempty"`
	Privileged   bool     `json:",omitempty"`
	AllowPrivEsc bool     `json:",omitempty"` // allowPrivilegeEscalation is not false
	RunAsNonRoot bool     `json:",omitempty"` // effective value: the container's, else the pod's
	AddedCaps    []string `json:",omitempty"`
}

type Pod struct {
	Namespace, Name, Workload, Node string
	Containers                      []Container
	Static                          bool              // mirror pod: it costs, but its requests cannot be changed via the API
	PVCs                            []string          // PersistentVolumeClaims it mounts; absent in samples from older agents
	HostNetwork, HostPID, HostIPC   bool              `json:",omitempty"`
	HostPath                        bool              `json:",omitempty"` // mounts a hostPath volume
	NoEvict                         bool              `json:",omitempty"` // annotated cluster-autoscaler.kubernetes.io/safe-to-evict: "false" (spec 019)
	EvictRead                       bool              `json:",omitempty"` // the agent read that annotation; false from an older agent
	Labels                          map[string]string `json:",omitempty"` // pod labels without per-revision ones (KeepLabels), for cost by label (S30)
	EmptyDir                        bool              `json:",omitempty"` // mounts an emptyDir volume (S26)
	SafeEvict                       bool              `json:",omitempty"` // annotated safe-to-evict: "true", which lifts the local-storage block (S26)
	GitOps                          string            `json:",omitempty"` // "argocd" or "flux" when that tool owns the workload (GitOpsOf, S95); absent from older agents
}

// Line is one row of cost; Workload is empty on namespace rows.
type Line struct {
	Namespace, Workload string
	Pods                int
	Monthly             float64
	// Usage in percent of the request (S50), over the containers with both; nil when there is none.
	CPUPct, MemPct *float64 `json:",omitempty"`
	req, used      Resources
	// Its part of the nodes' idle cost (S51); set only by ShareIdle.
	IdleShare float64 `json:",omitempty"`
	idle      float64
	// GPUs requested by its pods and what they cost per month (already in Monthly); GPUEstimate: a node's GPU price is an estimate (spec 044).
	GPUs        int64   `json:",omitempty"`
	GPUMonthly  float64 `json:",omitempty"`
	GPUEstimate bool    `json:",omitempty"`
}

type podUse struct {
	a Resources
	p Prices
}

type Rec struct {
	Namespace, Workload, Container string
	Pods                           int
	Request, Recommended, Limit    Resources
	MonthlySaving                  float64 // negative when the request must grow
	OOMKilled                      bool    // memory was floored at the last OOM kill
	Throttled                      bool    // CPU usage reaches the limit: raise the limit, the request alone will not help
	HPA                            *HPARef `json:",omitempty"` // an HPA scales this workload: changing a request can change its replica count
	Explanation                    string  `json:",omitempty"` // one sentence: how the values came out (see Explain)
	// What MarkHPA needs to turn a request change into a target advice (spec 020); not part of the report.
	CPUCost, MemCost, CPUSaving float64 `json:"-"`
	// For the CSV (S20b): an example pod (the first seen), the peak usage over the pods, and what the container costs now per month.
	Pod         string  `json:",omitempty"`
	CPUUsage    int64   `json:",omitempty"`
	MemUsage    int64   `json:",omitempty"`
	MonthlyCost float64 `json:",omitempty"`
	Sidecar     bool    `json:",omitempty"` // a native sidecar: the webhook does not apply its size, the patch does (spec 031)
	Injected    bool    `json:",omitempty"` // a sidecar that is not in the owner's pod template: no patch and no PR
	// LimitRange: the namespace's LimitRange rejects the recommended size (see MarkLimitRanges).
	LimitRange bool   `json:",omitempty"`
	MemGrowing bool   `json:",omitempty"` // memory is leaking (spec 039); only the explanation changes
	GitOps     string `json:",omitempty"` // "argocd" or "flux": the workload is managed in Git, a kubectl patch would be reverted (S95)
	// ResourceQuota (spec 056): QuotaNote says the namespace's quota capped Recommended (or could not be checked);
	// QuotaBlocked: no room, the increase is taken off (see MarkQuotas).
	QuotaNote    string `json:",omitempty"`
	QuotaBlocked bool   `json:",omitempty"`
}

type Report struct {
	Nodes                int
	Capacity             Resources
	Monthly, IdleMonthly float64
	// NodeModes: nodes and node cost per way of managing the nodes (spec 035). The lines sum to Monthly. Not part of the
	// cost math; absent when there are no nodes.
	NodeModes             []NodeModeLine `json:",omitempty"`
	Namespaces, Workloads []Line
	Recs                  []Rec
	// Labels: per label key, what the pods with each value cost, and the pods without the key last (S30). Same total as Namespaces.
	Labels map[string][]LabelLine `json:",omitempty"`
	// IdleUnshared: the idle of nodes whose pods cost nothing, which no line gets (S51); set only by ShareIdle.
	IdleUnshared float64 `json:",omitempty"`
	idleUnshared float64
	// GPUs no pod requested, and what they cost per month (already in IdleMonthly); GPUEstimate: some GPU price is an estimate (spec 044).
	IdleGPUs       int64   `json:",omitempty"`
	IdleGPUMonthly float64 `json:",omitempty"`
	GPUEstimate    bool    `json:",omitempty"`
	GPUNoRate      bool    `json:",omitempty"` // some GPU node had no CPU and memory rate, so its whole price is on the GPUs
	Risks          []Risk  `json:",omitempty"` // workloads at risk (spec 033); set by the caller from Risks
	Sizes          []Size  `json:"-"`          // served to the workload autoscaler (GET /v1/clusters/{id}/recommendations), not in the report
}

// Size is one container's recommended requests before the 20% filter that makes Recs: once the autoscaler has applied a
// rec, the running request equals it and Recs drops it, but the next rollout must still get it (spec 009).
type Size struct {
	Namespace, Workload, Container string
	Requests                       Resources
}

// Build charges each container its request plus its usage above the request (burst), fitted into its node (see share),
// so on every listed node charges + idle = node cost (spec 001). A pod on a node not in nodes is charged fallback, unfitted.
// It recommends requests for containers whose peak usage is far from what they ask for.
// shortcut: init containers that are not sidecars, and pod overhead, are ignored; add them when the numbers prove to matter on a real cluster.
// Each node is priced at its own Prices, or at fallback when those are zero.
func Build(nodes []Node, pods []Pod, fallback Prices) Report {
	byNode := map[string]Prices{}
	for _, n := range nodes {
		byNode[n.Name] = orElse(n.Prices, fallback)
	}
	var r Report
	for _, n := range nodes {
		r.Nodes++
		r.Capacity = add(r.Capacity, n.Capacity)
		r.Monthly += byNode[n.Name].Monthly(n.Capacity)
	}
	r.NodeModes = BuildNodeModes(nodes, func(n Node) float64 { return byNode[n.Name].Monthly(n.Capacity) })

	gpu := gpuPrices(nodes, byNode) // rewrites byNode to CPU and memory only on GPU nodes
	type agg struct {
		pods           int
		req, lim, peak Resources
		oom            bool
		sidecar        bool // in any replica: mid-rollout, the webhook must not size a name that is a sidecar in the new template
		injected       bool
		oomFloor       int64
		manLim         int64    // the highest manifest memory limit, for MemCap
		uses           []podUse // one per replica, for the per-pod saving
		pod            string   // the first pod seen
		gitops         string
	}
	reqs, bursts, gpuReq := map[string]Resources{}, map[string]Resources{}, map[string]int64{}
	for _, pod := range pods {
		for _, c := range pod.Containers {
			gpuReq[pod.Node] += c.GPU
			reqs[pod.Node] = add(reqs[pod.Node], c.Request)
			bursts[pod.Node] = add(bursts[pod.Node], excess(c.Usage, c.Request))
		}
	}
	type fit struct{ req, burst Prices } // a node's prices scaled by share
	fits, idle := map[string]fit{}, map[string]float64{}
	for _, n := range nodes {
		p, rq, b := byNode[n.Name], reqs[n.Name], bursts[n.Name]
		rc, bc := share(n.Capacity.MilliCPU, rq.MilliCPU, b.MilliCPU)
		rm, bm := share(n.Capacity.MemBytes, rq.MemBytes, b.MemBytes)
		fits[n.Name] = fit{Prices{p.CPUHour * rc, p.GiBHour * rm}, Prices{p.CPUHour * bc, p.GiBHour * bm}}
		idle[n.Name] = p.Monthly(excess(n.Capacity, add(rq, b)))
		if g, ok := gpu[n.Name]; ok {
			free := max(g.units-gpuReq[n.Name], 0)
			r.IdleGPUs += free
			r.IdleGPUMonthly += float64(free) * g.unit
			r.GPUEstimate = r.GPUEstimate || g.estimate
			r.GPUNoRate = r.GPUNoRate || g.noRate
			idle[n.Name] += float64(free) * g.unit
		}
		r.IdleMonthly += idle[n.Name]
	}
	nsLines := map[string]*Line{}
	wlLines := map[[2]string]*Line{}
	conts := map[ckey]*agg{}
	podCost := make([]float64, 0, len(pods))

	for _, pod := range pods {
		p, ok := byNode[pod.Node]
		f := fits[pod.Node]
		if !ok {
			p, f = fallback, fit{fallback, fallback}
		}
		var cost, gpuCost float64
		var gpus int64
		var req, used Resources
		for _, c := range pod.Containers {
			if g, ok := gpu[pod.Node]; ok && c.GPU > 0 {
				k := 1.0 // requests above the node's GPUs: only a stale snapshot, scale to fit as share does
				if need := gpuReq[pod.Node]; need > g.units {
					k = float64(g.units) / float64(need)
				}
				gpus += c.GPU
				gpuCost += float64(c.GPU) * g.unit * k
			}
			if c.HasUsage && c.Request.MilliCPU > 0 {
				req.MilliCPU += c.Request.MilliCPU
				used.MilliCPU += c.Usage.MilliCPU
			}
			if c.HasUsage && c.Request.MemBytes > 0 {
				req.MemBytes += c.Request.MemBytes
				used.MemBytes += c.Usage.MemBytes
			}
			a := Max(c.Request, c.Usage)
			cost += f.req.Monthly(c.Request) + f.burst.Monthly(excess(c.Usage, c.Request))
			if !c.HasUsage || pod.Static {
				continue // never size what we have not measured or cannot change
			}
			k := ckey{pod.Namespace, pod.Workload, c.Name}
			g := conts[k]
			if g == nil {
				g = &agg{}
				conts[k] = g
			}
			if g.pods == 0 {
				g.pod = pod.Name
			}
			g.gitops = cmp.Or(g.gitops, pod.GitOps)
			g.sidecar, g.injected = g.sidecar || c.Sidecar, g.injected || c.Injected
			g.pods++
			g.req = Max(g.req, c.Request)
			g.lim = Max(g.lim, c.Limit)
			g.peak = Max(g.peak, c.Usage)
			g.manLim = max(g.manLim, cmp.Or(c.ManifestMemLimit, c.Limit.MemBytes))
			if c.OOMKilled { // the floor at the kill: a limit the autoscaler raised since must not raise the next rec
				g.oom, g.oomFloor = true, max(g.oomFloor, cmp.Or(c.OOMFloor, OOMFloor(c.Request.MemBytes, c.Limit.MemBytes)))
			}
			g.uses = append(g.uses, podUse{a, p}) // unfitted: the saving compares list prices of today's and the recommended size
		}
		cost += gpuCost
		podCost = append(podCost, cost)
		est := gpus > 0 && gpu[pod.Node].estimate
		for _, l := range []*Line{
			line(nsLines, pod.Namespace, Line{Namespace: pod.Namespace}),
			line(wlLines, [2]string{pod.Namespace, pod.Workload}, Line{Namespace: pod.Namespace, Workload: pod.Workload}),
		} {
			l.add(cost, req, used)
			l.GPUs, l.GPUMonthly, l.GPUEstimate = l.GPUs+gpus, l.GPUMonthly+gpuCost, l.GPUEstimate || est
		}
	}
	charged := map[string]float64{} // per node, what its pods cost
	for i, pod := range pods {
		charged[pod.Node] += podCost[i]
	}
	for i, pod := range pods {
		if podCost[i] > 0 {
			s := idle[pod.Node] * podCost[i] / charged[pod.Node]
			nsLines[pod.Namespace].idle += s
			wlLines[[2]string{pod.Namespace, pod.Workload}].idle += s
		}
	}
	for _, n := range nodes {
		if charged[n.Name] == 0 {
			r.idleUnshared += idle[n.Name]
		}
	}
	r.Namespaces = sorted(nsLines)
	r.Workloads = sorted(wlLines)
	r.Labels = byLabel(pods, podCost)

	for k, g := range conts {
		rec := Floor(Resources{int64(math.Ceil(float64(g.peak.MilliCPU) * cpuHeadroom)), ceilMi(float64(g.peak.MemBytes) * memHeadroom)})
		// A request below the minimum is never raised to it: only real usage may raise a request (S36).
		if g.req.MilliCPU > 0 {
			rec.MilliCPU = min(rec.MilliCPU, max(g.req.MilliCPU, int64(math.Ceil(float64(g.peak.MilliCPU)*cpuHeadroom))))
		}
		if g.req.MemBytes > 0 {
			rec.MemBytes = min(rec.MemBytes, max(g.req.MemBytes, ceilMi(float64(g.peak.MemBytes)*memHeadroom)))
		}
		rec.MemBytes = max(rec.MemBytes, g.oomFloor)
		if !g.sidecar { // the webhook sizes spec.containers only
			r.Sizes = append(r.Sizes, Size{k.ns, k.wl, k.c, rec}) // uncapped: Mutate applies MemCap and journals when it held
		}
		rec.MemBytes, _ = MemCap(rec.MemBytes, g.manLim) // so the dry-run shows what the webhook writes (P36c)
		throttled := throttled(g.peak.MilliCPU, g.lim.MilliCPU)
		if !Changed(g.req.MilliCPU, rec.MilliCPU) && !Changed(g.req.MemBytes, rec.MemBytes) && !throttled {
			continue
		}
		// A replica with a request below rec would show a negative saving from the floor alone (g.req is the largest
		// request). Per replica, rec is charged only up to what usage needs: the floor never counts as a cost (S36b).
		need := Resources{int64(math.Ceil(float64(g.peak.MilliCPU) * cpuHeadroom)), max(ceilMi(float64(g.peak.MemBytes)*memHeadroom), g.oomFloor)}
		var nowCPU, nowMem, save, saveCPU float64
		for _, u := range g.uses {
			after := Resources{min(rec.MilliCPU, max(u.a.MilliCPU, need.MilliCPU)), min(rec.MemBytes, max(u.a.MemBytes, need.MemBytes))}
			c, m := u.p.Monthly(Resources{MilliCPU: u.a.MilliCPU}), u.p.Monthly(Resources{MemBytes: u.a.MemBytes})
			ac := u.p.Monthly(Resources{MilliCPU: after.MilliCPU})
			nowCPU, nowMem = nowCPU+c, nowMem+m
			save += c + m - ac - u.p.Monthly(Resources{MemBytes: after.MemBytes})
			saveCPU += c - ac
		}
		r.Recs = append(r.Recs, Rec{k.ns, k.wl, k.c, g.pods, g.req, rec, g.lim, save, g.oom, throttled, nil, "", nowCPU, nowMem, saveCPU,
			g.pod, g.peak.MilliCPU, g.peak.MemBytes, nowCPU + nowMem, g.sidecar, g.injected, false, false, g.gitops, "", false})
	}
	slices.SortFunc(r.Recs, func(a, b Rec) int {
		return cmp.Or(cmp.Compare(b.MonthlySaving, a.MonthlySaving), cmp.Compare(a.Namespace+a.Workload+a.Container, b.Namespace+b.Workload+b.Container))
	})
	slices.SortFunc(r.Sizes, func(a, b Size) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Workload, b.Workload), cmp.Compare(a.Container, b.Container))
	})
	return r
}

type gpuNode struct {
	unit     float64 // monthly price of one GPU unit
	estimate bool
	noRate   bool
	units    int64
}

// gpuPrices prices the GPUs of every node that declares some: one unit = (node price - CPU and memory at the family's rates) / GPU
// units. Without family rates the whole price is on the GPUs; a remainder below 0 is clamped to 0; both are marked estimate.
// It scales prices[node] down to the CPU and memory part, so CPU and memory cost what they cost and the GPUs the rest (spec 044).
func gpuPrices(nodes []Node, prices map[string]Prices) map[string]gpuNode {
	out := map[string]gpuNode{}
	for _, n := range nodes {
		if n.GPU <= 0 {
			continue
		}
		p := prices[n.Name]
		total := p.Monthly(n.Capacity)
		est, rest := n.Family == nil || n.FamilyDerived, 0.0
		if n.Family != nil {
			rest = n.Family.Monthly(n.Capacity)
		}
		if rest > total {
			rest, est = total, true
		}
		if total > 0 {
			k := rest / total
			prices[n.Name] = Prices{p.CPUHour * k, p.GiBHour * k}
		}
		out[n.Name] = gpuNode{(total - rest) / float64(n.GPU), est, n.Family == nil, n.GPU}
	}
	return out
}

// GPUUnitMonthly is the monthly price of one GPU unit on every node that declares GPUs, as Build prices it (spec 044).
func GPUUnitMonthly(nodes []Node, fallback Prices) map[string]float64 {
	byNode := map[string]Prices{}
	for _, n := range nodes {
		byNode[n.Name] = orElse(n.Prices, fallback)
	}
	out := map[string]float64{}
	for name, g := range gpuPrices(nodes, byNode) {
		out[name] = g.unit
	}
	return out
}

// ShareIdle gives every line its part of the idle cost, per node in proportion to what its pods cost there (S51).
// On listed nodes, lines with their shares + IdleUnshared = node cost.
func (r *Report) ShareIdle() {
	for _, ls := range [][]Line{r.Namespaces, r.Workloads} {
		for i := range ls {
			ls[i].IdleShare = ls[i].idle
		}
	}
	r.IdleUnshared = r.idleUnshared
}

// ceilMi rounds bytes up to whole Mi, so the printed value is the real one.
func ceilMi(b float64) int64 { return int64(math.Ceil(b/(1<<20))) << 20 }

// Floor applies spec 002's minimums to a recommended request: CPU at least 10m, memory rounded up to Mi and at least 32Mi.
func Floor(r Resources) Resources {
	return Resources{max(r.MilliCPU, minMilliCPU), max(ceilMi(float64(r.MemBytes)), minMemBytes)}
}

// MemCap is the most memory the workload autoscaler gives a container whose manifest sets memory limit lim (0: none):
// twice that limit, rounded up to Mi (P36b), and never below Floor's 32Mi minimum. A lower mem is returned as is; capped
// says the cap held mem down.
func MemCap(mem, lim int64) (_ int64, capped bool) {
	if lim <= 0 || mem-lim <= lim { // no limit, or at most 2x it; written so it cannot overflow
		return mem, false
	}
	c := max(ceilMi(2*float64(lim)), minMemBytes)
	return min(mem, c), mem > c
}

// OOMFloor is the least memory request for a container OOM-killed with request req and limit lim (0: none):
// it was killed at its limit (or, with none, somewhere above its request), so never size below that.
func OOMFloor(req, lim int64) int64 { return max(req, ceilMi(float64(lim)*memHeadroom)) }
