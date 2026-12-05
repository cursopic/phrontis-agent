package cli

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cursopic/phrontis/internal/report"
)

// nodeModeNames are the group names the text report and the dashboard share (spec 035).
var nodeModeNames = map[report.Mode]string{
	report.ModeKarpenter: "Karpenter", report.ModeAutoMode: "EKS Auto Mode",
	report.ModeNodeGroup: "Managed node group", report.ModeUnknown: "Not determined",
}

// renderNodeModes prints one line per way the nodes are managed; the lines sum to the cluster line's cost. When every
// node is "Not determined" the one line would only repeat the cluster total, so nothing is printed (as on the dashboard).
func renderNodeModes(out io.Writer, lines []report.NodeModeLine) {
	if !report.NodeModesTellSomething(lines) {
		return
	}
	for i, l := range lines {
		head := "         "
		if i == 0 {
			head = "node mgmt"
		}
		fmt.Fprintf(out, "%s %d node(s) %s · %.2f/month\n", head, l.Nodes, nodeModeNames[l.Mode], l.Monthly)
	}
}

func render(out io.Writer, r report.Report, p report.Prices, np []NodePrice, samples int, window time.Duration, windowed bool) {
	idlePct := 0.0
	if r.Monthly > 0 {
		idlePct = 100 * r.IdleMonthly / r.Monthly
	}
	fmt.Fprintf(out, "cluster  %d nodes · %s vCPU · %.1f GiB · %.2f/month · idle %.2f (%.0f%%)\n",
		r.Nodes, cores(r.Capacity.MilliCPU), float64(r.Capacity.MemBytes)/(1<<30), r.Monthly, r.IdleMonthly, idlePct)
	renderNodeModes(out, r.NodeModes)
	bySource := map[string]int{}
	for _, x := range np {
		bySource[x.Source]++
	}
	if len(bySource) == 0 || len(bySource) == 1 && bySource["flat"] > 0 {
		fmt.Fprintf(out, "prices   %.4f per vCPU-hour, %.4f per GiB-hour (flat; set --cpu-hour/--gib-hour from your bill)\n", p.CPUHour, p.GiBHour)
	} else {
		var parts []string
		for _, s := range slices.Sorted(maps.Keys(bySource)) {
			parts = append(parts, fmt.Sprintf("%d %s", bySource[s], s))
		}
		fmt.Fprintf(out, "prices   nodes: %s; flat rate %.4f per vCPU-hour, %.4f per GiB-hour where \"flat\"\n", strings.Join(parts, ", "), p.CPUHour, p.GiBHour)
		fmt.Fprintln(out, "         cloud prices are USD list prices, before discounts or savings plans")
	}
	fmt.Fprintf(out, "usage    %s of %d sample(s) over %s", basis(windowed), samples, window)
	if window < 24*time.Hour {
		fmt.Fprint(out, "; size on days of data, not minutes")
	}
	fmt.Fprint(out, "\n")
	idleHead, idleCols := "", func(report.Line) string { return "" }
	if shareIdle {
		fmt.Fprintf(out, "idle     shared per node by cost; %.2f of nodes with no charged pods is in no row\n", r.IdleUnshared)
		idleHead = "\tIDLE SHARE\tWITH IDLE"
		idleCols = func(l report.Line) string { return fmt.Sprintf("\t%.2f\t%.2f", l.IdleShare, l.Monthly+l.IdleShare) }
	}
	fmt.Fprintln(out)

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAMESPACE\tPODS\tCOST/MONTH"+idleHead+"\tCPU USED/REQ\tMEM USED/REQ")
	for _, l := range r.Namespaces {
		fmt.Fprintf(w, "%s\t%d\t%.2f%s\t%s\t%s\n", l.Namespace, l.Pods, l.Monthly, idleCols(l), percent(l.CPUPct), percent(l.MemPct))
	}
	w.Flush()
	fmt.Fprintln(out)
	w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKLOAD\tNAMESPACE\tPODS\tCOST/MONTH"+idleHead+"\tCPU USED/REQ\tMEM USED/REQ")
	for _, l := range r.Workloads {
		fmt.Fprintf(w, "%s\t%s\t%d\t%.2f%s\t%s\t%s\n", l.Workload, l.Namespace, l.Pods, l.Monthly, idleCols(l), percent(l.CPUPct), percent(l.MemPct))
	}
	w.Flush()
	renderGPU(out, r)

	if len(r.Recs) == 0 {
		fmt.Fprintln(out, "\nno rightsizing changes worth making")
		return
	}
	var total float64
	head := "peak +20% CPU, +30% memory"
	if windowed {
		head = "p95 CPU +20%, peak memory +30%"
	}
	fmt.Fprintf(out, "\nRIGHTSIZING (%s; memory never below an OOM kill)\n", head)
	w = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKLOAD\tNAMESPACE\tCONTAINER\tPODS\tCPU REQ → REC\tMEM REQ → REC\tSAVING/MONTH\tNOTE")
	for _, x := range r.Recs {
		total += x.MonthlySaving
	}
	shown := top(r.Recs)
	for _, x := range shown {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s → %s\t%s → %s\t%.2f\t%s\n", x.Workload, x.Namespace, x.Container, x.Pods,
			milli(x.Request.MilliCPU), milli(x.Recommended.MilliCPU), mebi(x.Request.MemBytes), mebi(x.Recommended.MemBytes), x.MonthlySaving, note(x))
	}
	w.Flush()
	fmt.Fprintln(out, "\nWHY")
	for _, x := range shown {
		fmt.Fprintf(out, "%s/%s/%s: %s\n", x.Namespace, x.Workload, x.Container, x.Explanation)
	}
	if n := len(r.Recs) - len(shown); n > 0 {
		fmt.Fprintf(out, "\n%d more recommendation(s) with a smaller saving not shown (--top %d); the net saving below covers them too\n", n, topN)
	}
	fmt.Fprintf(out, "\nnet saving %.2f/month; it reaches the bill only once nodes scale down to fit\n", total)
}

// renderGPU prints what GPUs cost per workload and the idle ones; nothing when no node has a GPU (spec 044).
func renderGPU(out io.Writer, r report.Report) {
	var ls []report.Line
	for _, l := range r.Workloads {
		if l.GPUs > 0 {
			ls = append(ls, l)
		}
	}
	if len(ls) == 0 && r.IdleGPUs == 0 {
		return
	}
	est := ""
	if r.GPUNoRate {
		est = " (estimate: no CPU and memory rate, so the whole node price is on the GPUs)"
	} else if r.GPUEstimate {
		est = " (estimate: CPU and memory priced like the cluster's other nodes)"
	}
	fmt.Fprintf(out, "\nGPU      %d idle, %.2f/month%s\n", r.IdleGPUs, r.IdleGPUMonthly, est)
	if len(ls) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "WORKLOAD\tNAMESPACE\tGPUS\tGPU COST/MONTH")
		for _, l := range ls {
			fmt.Fprintf(w, "%s\t%s\t%d\t%.2f\n", l.Workload, l.Namespace, l.GPUs, l.GPUMonthly)
		}
		w.Flush()
	}
}

// renderRisks prints the workloads at risk; nothing when there are none.
func renderRisks(out io.Writer, risks []report.Risk) {
	if len(risks) == 0 {
		return
	}
	fmt.Fprintf(out, "\nAT RISK (%d)\n", len(risks))
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "WORKLOAD\tNAMESPACE\tCONTAINER\tREASON")
	for _, x := range risks {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", x.Workload, x.Namespace, cmp.Or(x.Container, "-"), x.Detail)
	}
	w.Flush()
}

// percent prints a share of the request; "-" when nothing measured has one.
func percent(p *float64) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", *p)
}

// note says why a rec is unusual and which limit must rise with it (a request above its limit is rejected).
func note(x report.Rec) string {
	var n []string
	switch {
	case x.Injected:
		n = append(n, "sidecar, not in the manifest")
	case x.Sidecar:
		n = append(n, "sidecar")
	}
	if x.OOMKilled {
		n = append(n, "OOM-killed")
	}
	if x.Throttled {
		n = append(n, "CPU-throttled")
	}
	if x.Limit.MilliCPU > 0 && x.Recommended.MilliCPU > x.Limit.MilliCPU {
		n = append(n, "CPU limit "+milli(x.Limit.MilliCPU)+" → "+milli(x.Recommended.MilliCPU))
	}
	if x.Limit.MemBytes > 0 && x.Recommended.MemBytes > x.Limit.MemBytes {
		n = append(n, "mem limit "+mebi(x.Limit.MemBytes)+" → "+mebi(x.Recommended.MemBytes))
	}
	if h := x.HPA; h != nil {
		if len(h.Advice) == 0 {
			n = append(n, "HPA: "+h.Name+hpaRes(h))
		}
		for _, a := range h.Advice { // the advice names the HPA itself
			n = append(n, a.Text(h.Name))
		}
	}
	if x.LimitRange {
		n = append(n, "the namespace's LimitRange rejects this size")
	}
	if x.QuotaNote != "" {
		n = append(n, x.QuotaNote)
	}
	return strings.Join(n, "; ")
}

// renderStorage prints the STORAGE section; nothing when the cluster has no volumes.
func renderStorage(out io.Writer, s report.Storage) {
	if s.Total.Volumes == 0 {
		return
	}
	fmt.Fprintln(out, "\nSTORAGE (PersistentVolumes, provisioned GiB; separate from compute above)")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAMESPACE\tVOLUMES\tGiB\tCOST/MONTH\tNOTE")
	row := func(name string, l report.StorageLine) {
		note := ""
		if l.Unpriced > 0 {
			note = fmt.Sprintf("%d unpriced", l.Unpriced)
		}
		fmt.Fprintf(w, "%s\t%d\t%.1f\t%.2f\t%s\n", name, l.Volumes, l.GiB, l.Monthly, note)
	}
	for _, l := range s.Namespaces {
		row(l.Namespace, l)
	}
	if s.Unclaimed.Volumes > 0 {
		row("(unclaimed: no PVC bound)", s.Unclaimed)
	}
	row("total", s.Total)
	w.Flush()
}

// renderLoadBalancers prints the LOAD BALANCERS section; nothing when there are none.
func renderLoadBalancers(out io.Writer, s report.LoadBalancers) {
	if s.Total.Count == 0 {
		return
	}
	fmt.Fprintln(out, "\nLOAD BALANCERS (hourly charge only; LCU and data processed are usage-based and not included; separate from compute above)")
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAMESPACE\tLOAD BALANCERS\tCOST/MONTH\tNOTE")
	row := func(name string, l report.LBLine) {
		note := ""
		if l.Unpriced > 0 {
			note = fmt.Sprintf("%d unpriced", l.Unpriced)
		}
		fmt.Fprintf(w, "%s\t%d\t%.2f\t%s\n", name, l.Count, l.Monthly, note)
	}
	for _, l := range s.Namespaces {
		row(l.Namespace, l)
	}
	row("total", s.Total)
	w.Flush()
}

func cores(m int64) string { return fmt.Sprintf("%.1f", float64(m)/1000) }
func milli(m int64) string {
	if m == 0 {
		return "none"
	}
	return fmt.Sprintf("%dm", m)
}
func mebi(b int64) string {
	if b == 0 {
		return "none"
	}
	return fmt.Sprintf("%dMi", (b+(1<<20)-1)>>20)
}

func hpaRes(h *report.HPARef) string {
	if len(h.Resources) == 0 {
		return ""
	}
	return " (" + strings.Join(h.Resources, ", ") + ")"
}
