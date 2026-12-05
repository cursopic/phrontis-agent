package report

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Quota is one ResourceQuota of a namespace. Scoped is true when it has scopes or a scopeSelector: it covers only some pods
// and is not checked. Hard and Used are keyed by the quota's resource names ("requests.cpu", "limits.memory", "cpu"...).
type Quota struct {
	Namespace, Name string
	Scoped          bool
	Hard, Used      map[string]resource.Quantity
}

// room is what is left of one resource in one namespace: the least of hard-used over the quotas that name it.
type room struct {
	free int64
	name string // the quota that holds the least
	set  bool
}

// MarkQuotas caps every increase in recs to the free room of its namespace's ResourceQuotas and sets Rec.QuotaNote and
// Rec.QuotaBlocked (spec 056). Recommended itself is capped, so Apply and Open PR send the capped size. An increase
// costs (new - old) x Pods; Pods stands for the replicas, and counts as 1 when it is 0. Recs of a namespace share its room:
// OOM-killed first, then throttled, then the rest, each group by the size of the increase, largest first. Decreases are
// never touched. MonthlySaving and CPUSaving follow the capped request (the saving is linear in it) and recs are re-sorted as Build does. Call it after MarkLimitRanges.
// shortcut: a limit is checked only when the container has one and it rises to the new request; pod-count and object quotas are ignored.
func MarkQuotas(recs []Rec, quotas []Quota) {
	if len(quotas) == 0 {
		return
	}
	rooms := map[string]*[4]room{} // by namespace; cpu req, mem req, cpu limit, mem limit
	scoped := map[string]bool{}
	keys := [4][]string{{"requests.cpu", "cpu"}, {"requests.memory", "memory"}, {"limits.cpu"}, {"limits.memory"}}
	for _, q := range quotas {
		if q.Scoped {
			scoped[q.Namespace] = true
			continue
		}
		rs := rooms[q.Namespace]
		if rs == nil {
			rs = new([4]room)
			rooms[q.Namespace] = rs
		}
		for i := range keys {
			for _, k := range keys[i] {
				h, ok := q.Hard[k]
				if !ok {
					continue
				}
				f := unit(i, h) - unit(i, q.Used[k])
				if !rs[i].set || f < rs[i].free {
					rs[i] = room{f, q.Name, true}
				}
			}
		}
	}
	resaved := false
	byNS := map[string][]int{}
	for i := range recs {
		r := &recs[i]
		if r.Recommended.MilliCPU > r.Request.MilliCPU || r.Recommended.MemBytes > r.Request.MemBytes {
			byNS[r.Namespace] = append(byNS[r.Namespace], i)
		}
	}
	group := func(r *Rec) int {
		switch {
		case r.OOMKilled:
			return 0
		case r.Throttled:
			return 1
		}
		return 2
	}
	size := func(r *Rec) int64 {
		return (max(r.Recommended.MilliCPU-r.Request.MilliCPU, 0) + max(r.Recommended.MemBytes-r.Request.MemBytes, 0)>>20) * int64(max(r.Pods, 1))
	}
	defer func() {
		if resaved { // same order as Build
			slices.SortFunc(recs, func(a, b Rec) int {
				return cmp.Or(cmp.Compare(b.MonthlySaving, a.MonthlySaving), cmp.Compare(a.Namespace+a.Workload+a.Container, b.Namespace+b.Workload+b.Container))
			})
		}
	}()
	for ns, idx := range byNS {
		slices.SortStableFunc(idx, func(a, b int) int {
			return cmp.Or(cmp.Compare(group(&recs[a]), group(&recs[b])), cmp.Compare(size(&recs[b]), size(&recs[a])))
		})
		rs := rooms[ns]
		for _, i := range idx {
			r := &recs[i]
			if scoped[ns] {
				r.QuotaNote = "Quota with scopes not checked"
			}
			if rs == nil {
				continue
			}
			n := int64(max(r.Pods, 1))
			var notes []string
			memSaving := r.MonthlySaving - r.CPUSaving
			for res := 0; res < 2; res++ {
				cur, req, lim := &r.Recommended.MilliCPU, r.Request.MilliCPU, r.Limit.MilliCPU
				if res == 1 {
					cur, req, lim = &r.Recommended.MemBytes, r.Request.MemBytes, r.Limit.MemBytes
				}
				if *cur <= req {
					continue
				}
				old := *cur
				// Cap by the request room and by the limit room (the limit rises to the new request when it is below it),
				// then take the room for what is left, so a cut-back increase gives its room back.
				parts := [2]struct {
					slot int
					base int64
				}{{res, req}, {res + 2, lim}}
				for _, part := range parts {
					rm := &rs[part.slot]
					if !rm.set || part.slot >= 2 && lim <= 0 || *cur <= part.base {
						continue
					}
					fit := max(rm.free, 0) / n
					switch {
					case fit > 0 && *cur-part.base > fit:
						notes = append(notes, fmt.Sprintf("Capped by ResourceQuota %s/%s: %s free", ns, rm.name, show(part.slot, rm.free)))
					case fit <= 0 && part.slot >= 2:
						notes = append(notes, fmt.Sprintf("Capped by ResourceQuota %s/%s: limit room is used up, the request rises only to the current limit", ns, rm.name))
					case fit <= 0:
						notes = append(notes, fmt.Sprintf("Raise ResourceQuota %s/%s or free requests first", ns, rm.name))
					}
					*cur = min(*cur, part.base+fit)
				}
				*cur = max(*cur, req)
				for _, part := range parts {
					if rm := &rs[part.slot]; rm.set && (part.slot < 2 || lim > 0) && *cur > part.base {
						rm.free -= (*cur - part.base) * n
					}
				}
				// The saving is linear in the request change: keep the share of the increase that is left.
				if *cur != old {
					f := float64(req-*cur) / float64(req-old)
					if res == 0 {
						r.CPUSaving *= f
					} else {
						memSaving *= f
					}
				}
			}
			if sv := r.CPUSaving + memSaving; sv != r.MonthlySaving {
				r.MonthlySaving, resaved = sv, true
			}
			// Blocked only when no increase is left; a smaller one is a cap and Apply stays.
			r.QuotaBlocked = len(notes) > 0 && r.Recommended.MilliCPU <= r.Request.MilliCPU && r.Recommended.MemBytes <= r.Request.MemBytes
			if len(notes) > 0 {
				if r.QuotaNote != "" {
					notes = append(notes, r.QuotaNote)
				}
				r.QuotaNote = strings.Join(dedupe(notes), "; ")
			}
		}
	}
}

// unit is q in the unit of slot: millicores for CPU (slots 0, 2), bytes for memory.
func unit(slot int, q resource.Quantity) int64 {
	if slot%2 == 0 {
		return q.MilliValue()
	}
	return q.Value()
}

func show(slot int, v int64) string {
	if slot%2 == 0 {
		return resource.NewMilliQuantity(v, resource.DecimalSI).String()
	}
	return resource.NewQuantity(v, resource.BinarySI).String()
}

// dedupe drops repeated sentences, keeping the first of each in order.
func dedupe(notes []string) []string {
	var out []string
	for _, n := range notes {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}
