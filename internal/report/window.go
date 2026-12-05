package report

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
)

type ckey struct{ ns, wl, c string }

// Window folds samples taken over time into one snapshot: the latest sample's pods, with each container's usage
// replaced by the p95 CPU and the peak memory of that workload's container across every sample and replica.
// shortcut: keeps every CPU value in memory (8 bytes × samples × replicas); move to a bucketed histogram when a window outgrows RAM.
type Window struct {
	Samples int
	Leak    bool // keep each container's memory per hour, for Leaks (16 bytes per hour and pod container); off, a Window keeps none
	cpu     map[ckey][]int64
	cpuSum  map[ckey]int64
	span    map[ckey][2]time.Time // times of the first and last sample with usage
	mem     map[ckey]int64
	series  map[ckey]map[string]*memSeries // memory by container and pod name, only when Leak is set
	oom     map[ckey]int64                 // OOM-killed in the window: the highest OOMFloor seen at a kill
	last    []Pod
	seen    map[[2]string]Pod          // each Deployment's and StatefulSet's latest pod, for Seen
	lb      map[[2]string]LoadBalancer // S88: each load balancer merged over the samples, see AddLBs
	lbSpan  map[[2]string][2]time.Time // S88: first and last sample time that listed it
}

// Add takes one sample and the time it was taken; call it oldest first.
func (w *Window) Add(at time.Time, pods []Pod) {
	if w.cpu == nil {
		w.cpu, w.cpuSum, w.span, w.mem, w.oom, w.seen = map[ckey][]int64{}, map[ckey]int64{}, map[ckey][2]time.Time{}, map[ckey]int64{}, map[ckey]int64{}, map[[2]string]Pod{}
	}
	if w.Leak && w.series == nil {
		w.series = map[ckey]map[string]*memSeries{}
	}
	w.Samples++
	w.last = pods
	for _, p := range pods {
		if kind, _, _ := strings.Cut(p.Workload, "/"); kind == "Deployment" || kind == "StatefulSet" {
			w.seen[[2]string{p.Namespace, p.Workload}] = p
		}
		for _, c := range p.Containers {
			k := ckey{p.Namespace, p.Workload, c.Name}
			if c.OOMKilled {
				w.oom[k] = max(w.oom[k], OOMFloor(c.Request.MemBytes, c.Limit.MemBytes))
			}
			if c.HasUsage {
				w.cpu[k] = append(w.cpu[k], c.Usage.MilliCPU)
				w.cpuSum[k] += c.Usage.MilliCPU
				sp := w.span[k]
				if sp[0].IsZero() {
					sp[0] = at
				}
				sp[1] = at
				w.span[k] = sp
				w.mem[k] = max(w.mem[k], c.Usage.MemBytes)
				if w.Leak {
					if w.series[k] == nil {
						w.series[k] = map[string]*memSeries{}
					}
					if w.series[k][p.Name] == nil {
						w.series[k][p.Name] = &memSeries{}
					}
					w.series[k][p.Name].add(at, c.Usage.MemBytes)
				}
			}
		}
	}
}

// Leaks lists the containers where Leak holds for at least one pod, with the growth of the pod that grew most.
func (w *Window) Leaks() []Leaked {
	var out []Leaked
	for k, pods := range w.series {
		var best Leaked
		for _, s := range pods {
			if d, p, ok := Leak(s.samples()); ok && p > best.Pct {
				best = Leaked{k.ns, k.wl, k.c, d, p}
			}
		}
		if best.Days > 0 {
			out = append(out, best)
		}
	}
	return out
}

// Pods returns the latest sample's pods with the folded usage.
func (w *Window) Pods() []Pod { return w.fold(w.last) }

// Seen is Pods plus the latest pod of each Deployment and StatefulSet in the window, so one scaled to 0 since keeps its
// size (and its OOM floor) for the workload autoscaler. Read only Sizes from it: a running workload is counted twice.
func (w *Window) Seen() []Pod {
	return w.fold(slices.AppendSeq(slices.Clone(w.last), maps.Values(w.seen)))
}

func (w *Window) fold(pods []Pod) []Pod {
	out := make([]Pod, len(pods))
	for i, p := range pods {
		p.Containers = slices.Clone(p.Containers)
		for j := range p.Containers {
			c := &p.Containers[j]
			k := ckey{p.Namespace, p.Workload, c.Name}
			c.OOMFloor, c.OOMKilled = w.oom[k]
			if v := w.cpu[k]; len(v) > 0 {
				slices.Sort(v)
				c.Usage, c.HasUsage = Resources{v[(len(v)*95+99)/100-1], w.mem[k]}, true // ceil(0.95n)-th smallest
				c.CPUAvg, c.CPUPeak, c.CPUN = w.cpuSum[k]/int64(len(v)), v[len(v)-1], len(v)
				c.CPUFirst, c.CPULast = w.span[k][0], w.span[k][1]
			}
		}
		out[i] = p
	}
	return out
}

func orElse(p, fallback Prices) Prices {
	if p == (Prices{}) {
		return fallback
	}
	return p
}

// Changed reports whether rec is worth applying over the current request cur: cur is unset or rec is at least 20% away.
func Changed(cur, rec int64) bool {
	return cur == 0 || math.Abs(float64(rec-cur)) >= material*float64(cur)
}

func (l *Line) add(cost float64, req, used Resources) {
	l.Pods++
	l.Monthly += cost
	l.req, l.used = add(l.req, req), add(l.used, used)
}

// pct is used in percent of req; nil when nothing is requested.
func pct(used, req int64) *float64 {
	if req == 0 {
		return nil
	}
	p := 100 * float64(used) / float64(req)
	return &p
}

func line[K comparable](m map[K]*Line, k K, zero Line) *Line {
	if m[k] == nil {
		m[k] = &zero
	}
	return m[k]
}

func sorted[K comparable](m map[K]*Line) []Line {
	out := make([]Line, 0, len(m))
	for _, l := range m {
		l.CPUPct, l.MemPct = pct(l.used.MilliCPU, l.req.MilliCPU), pct(l.used.MemBytes, l.req.MemBytes)
		out = append(out, *l)
	}
	slices.SortFunc(out, func(a, b Line) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(a.Namespace+a.Workload, b.Namespace+b.Workload))
	})
	return out
}
