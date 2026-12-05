package report

import (
	"cmp"
	"slices"
	"time"
)

// LoadBalancer is one Service of type LoadBalancer with an assigned ingress. Kind is "classic", "nlb" or "unknown"
// (another controller or an unrecognised annotation: not priced).
type LoadBalancer struct {
	Name, Namespace, Kind string
	// S88: the agent counts the Ready pods that the Service selector matches. Both are absent from older agents, so an old
	// sample never reads as idle (HasSelector false).
	HasSelector bool `json:",omitempty"`
	Ready       int  `json:",omitempty"`
	// Set only by Window.LBs: the samples of the window that listed this Service. 0 is a live snapshot.
	Samples int `json:",omitempty"`
}

// IdleMinSpan is how long a Service must have been seen, over at least 2 samples, before the window calls it idle:
// a new Service has no ready pod for a moment.
const IdleMinSpan = time.Hour

// Idle is true when the Service has a selector and no Ready pod matches it. A Service without a selector is skipped:
// someone else maintains its endpoints.
func (l LoadBalancer) Idle() bool { return l.HasSelector && l.Ready == 0 }

// AddLBs takes one sample's load balancers; call it for every sample of the window, oldest first.
func (w *Window) AddLBs(at time.Time, lbs []LoadBalancer) {
	if w.lb == nil {
		w.lb, w.lbSpan = map[[2]string]LoadBalancer{}, map[[2]string][2]time.Time{}
	}
	for _, l := range lbs {
		k := [2]string{l.Namespace, l.Name}
		sp := [2]time.Time{at, at}
		if p, ok := w.lb[k]; ok {
			l.HasSelector, l.Ready, l.Samples = p.HasSelector && l.HasSelector, max(p.Ready, l.Ready), p.Samples
			sp[0] = w.lbSpan[k][0]
		}
		l.Samples++
		w.lb[k], w.lbSpan[k] = l, sp
	}
}

// LBs returns last with the window's verdict: a load balancer is Idle only if it was idle in every sample that listed it,
// and was listed in at least 2 samples spanning IdleMinSpan.
func (w *Window) LBs(last []LoadBalancer) []LoadBalancer {
	out := slices.Clone(last)
	for i, l := range out {
		k := [2]string{l.Namespace, l.Name}
		if p, ok := w.lb[k]; ok {
			out[i].HasSelector, out[i].Ready, out[i].Samples = p.HasSelector, p.Ready, p.Samples
			if sp := w.lbSpan[k]; p.Samples < 2 || sp[1].Sub(sp[0]) < IdleMinSpan {
				out[i].HasSelector = false
			}
		}
	}
	return out
}

// IdleLB is one idle load balancer; Priced is false when its kind has no hourly price.
type IdleLB struct {
	Name, Namespace string
	Monthly         float64
	Priced          bool
	Samples         int `json:",omitempty"` // samples of the window that listed it; absent in a live snapshot
}

// IdleLBs lists the idle load balancers (S88). They stay inside LoadBalancers' totals: they still bill.
type IdleLBs struct {
	Items    []IdleLB
	Monthly  float64
	Unpriced int
}

// BuildIdleLBs prices the idle ones of lbs like BuildLoadBalancers; nil when none is idle.
func BuildIdleLBs(lbs []LoadBalancer, hourly map[string]float64) *IdleLBs {
	var s IdleLBs
	for _, l := range lbs {
		if !l.Idle() {
			continue
		}
		price, ok := hourly[l.Kind]
		it := IdleLB{Name: l.Name, Namespace: l.Namespace, Priced: ok, Samples: l.Samples}
		if ok {
			it.Monthly = price * HoursPerMonth
			s.Monthly += it.Monthly
		} else {
			s.Unpriced++
		}
		s.Items = append(s.Items, it)
	}
	if len(s.Items) == 0 {
		return nil
	}
	slices.SortFunc(s.Items, func(a, b IdleLB) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return &s
}

// LBLine is one namespace's load balancers; Unpriced counts those whose kind has no hourly price.
type LBLine struct {
	Namespace string
	Count     int
	Monthly   float64
	Unpriced  int
}

// LoadBalancers is the hourly charge of load balancers, separate from compute (it never enters Report.Monthly).
// shortcut: LCU and data-processed charges are usage-based and not visible to a read-only agent, so they are not included.
type LoadBalancers struct {
	Namespaces []LBLine
	Total      LBLine
}

// BuildLoadBalancers prices each load balancer at hourly[kind] x HoursPerMonth; a missing kind leaves it unpriced.
func BuildLoadBalancers(lbs []LoadBalancer, hourly map[string]float64) LoadBalancers {
	var s LoadBalancers
	by := map[string]*LBLine{}
	for _, lb := range lbs {
		if by[lb.Namespace] == nil {
			by[lb.Namespace] = &LBLine{Namespace: lb.Namespace}
		}
		price, ok := hourly[lb.Kind]
		for _, x := range []*LBLine{by[lb.Namespace], &s.Total} {
			x.Count++
			if ok {
				x.Monthly += price * HoursPerMonth
			} else {
				x.Unpriced++
			}
		}
	}
	for _, l := range by {
		s.Namespaces = append(s.Namespaces, *l)
	}
	slices.SortFunc(s.Namespaces, func(a, b LBLine) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(b.Count, a.Count), cmp.Compare(a.Namespace, b.Namespace))
	})
	return s
}
