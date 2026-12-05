package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/cursopic/phrontis/internal/report"
)

// Spec 049 thresholds: a GPU is a candidate when its p95 is under gpuP95Max percent and its average under gpuAvgMax over --history.
const (
	gpuP95Max    = 30.0
	gpuAvgMax    = 20.0
	gpuMaxSlices = 7 // NVIDIA documents up to 7 MIG instances on one GPU; time-slicing replicas stop there too
)

const gpuNoDCGM = "No GPU utilisation in Prometheus: install the NVIDIA DCGM exporter"

// gpuShareRow is one GPU that could be shared. Saving is an estimate and is in no total.
type gpuShareRow struct {
	Node, GPU, Model    string
	Namespace, Workload string
	AvgPct, P95Pct      float64
	Replicas            int
	MIGProfile          string `json:",omitempty"` // for a model NVIDIA documents as MIG-capable
	MIGNote             string `json:",omitempty"`
	Saving              float64
}

type gpuSharing struct {
	Window string
	Rows   []gpuShareRow
	Saving float64 // estimate; not part of the cluster total or of the idle GPU line
	Basis  string
}

// DCGM exporter metrics (NVIDIA DCGM exporter docs, checked 2026-11-28): DCGM_FI_DEV_GPU_UTIL is a gauge in percent,
// DCGM_FI_DEV_FB_USED a gauge in MiB. Series carry the labels gpu, UUID, modelName, Hostname and, with Kubernetes mapping on,
// pod, namespace and container. Prometheus renames them to exported_pod and exported_namespace when the exporter pod's own labels clash.
func (s promSource) gpuQueries() (p95, avg, mem string) {
	sel := ""
	if s.selector != "" {
		sel = "{" + s.selector + "}"
	}
	h := fmt.Sprintf("%ds", int(s.history.Seconds()))
	p95 = fmt.Sprintf(`quantile_over_time(0.95, DCGM_FI_DEV_GPU_UTIL%s[%s:5m])`, sel, h)
	avg = fmt.Sprintf(`avg_over_time(DCGM_FI_DEV_GPU_UTIL%s[%s])`, sel, h)
	mem = fmt.Sprintf(`max_over_time(DCGM_FI_DEV_FB_USED%s[%s])`, sel, h)
	return
}

// MIG profiles per model, from the NVIDIA MIG user guide: "Supported GPUs"
// (https://docs.nvidia.com/datacenter/tesla/mig-user-guide/supported-gpus.html) and "Supported MIG Profiles"
// (https://docs.nvidia.com/datacenter/tesla/mig-user-guide/supported-mig-profiles.html), both read 2026-11-28.
// n is the guide's "Number of Instances" of that profile on one GPU. Profiles with +me and the whole-GPU 7g profile are left out,
// as are models whose profile table the guide does not give (H20) and the RTX PRO cards.
type migProfile struct {
	name string
	n    int
}

var migTables = map[string][]migProfile{
	"A100-40": {{"1g.5gb", 7}, {"1g.10gb", 4}, {"2g.10gb", 3}, {"3g.20gb", 2}, {"4g.20gb", 1}},
	"A100-80": {{"1g.10gb", 7}, {"1g.20gb", 4}, {"2g.20gb", 3}, {"3g.40gb", 2}, {"4g.40gb", 1}},
	"A30":     {{"1g.6gb", 4}, {"2g.12gb", 2}},
	"H100-80": {{"1g.10gb", 7}, {"1g.20gb", 4}, {"2g.20gb", 3}, {"3g.40gb", 2}, {"4g.40gb", 1}},
	"H100-94": {{"1g.12gb", 7}, {"1g.24gb", 4}, {"2g.24gb", 3}, {"3g.47gb", 2}, {"4g.47gb", 1}},
	"H100-96": {{"1g.12gb", 7}, {"1g.24gb", 4}, {"2g.24gb", 3}, {"3g.48gb", 2}, {"4g.48gb", 1}}, // H100 on GH200
	"H200":    {{"1g.18gb", 7}, {"1g.35gb", 4}, {"2g.35gb", 3}, {"3g.71gb", 2}, {"4g.71gb", 1}},
	"B200":    {{"1g.23gb", 7}, {"1g.45gb", 4}, {"2g.45gb", 3}, {"3g.90gb", 2}, {"4g.90gb", 1}},
	"GB200":   {{"1g.23gb", 7}, {"1g.47gb", 4}, {"2g.47gb", 3}, {"3g.93gb", 2}, {"4g.93gb", 1}},
	"B300":    {{"1g.34gb", 7}, {"1g.67gb", 4}, {"2g.67gb", 3}, {"3g.135gb", 2}, {"4g.135gb", 1}},
	"GB300":   {{"1g.31gb", 7}, {"1g.63gb", 4}, {"2g.63gb", 3}, {"3g.126gb", 2}, {"4g.126gb", 1}},
}

var modelSplit = regexp.MustCompile(`[^A-Z0-9]+`)

// migKey maps a DCGM modelName ("NVIDIA A100-SXM4-40GB", "NVIDIA H100 80GB HBM3", "NVIDIA H100 NVL", "NVIDIA GH200 480GB") to a
// migTables key by whole words, so "RTX A3000" is not an A30. "" when the model is not in the guide, or when its name does not say
// which memory variant it is (A100 or H100 without 40GB/80GB/94GB, or a bare "H100 PCIe"): then no profile is guessed.
func migKey(model string) string {
	w := map[string]bool{}
	for _, t := range modelSplit.Split(strings.ToUpper(model), -1) {
		w[t] = true
	}
	switch {
	case w["A100"] && w["40GB"] && !w["80GB"]:
		return "A100-40"
	case w["A100"] && w["80GB"] && !w["40GB"]:
		return "A100-80"
	case w["A30"]:
		return "A30"
	case w["GH200"]:
		return "H100-96"
	case w["H100"] && (w["NVL"] || w["94GB"]):
		return "H100-94"
	case w["H100"] && w["80GB"]:
		return "H100-80"
	case w["H200"]:
		return "H200"
	case w["GB200"]:
		return "GB200"
	case w["B200"]:
		return "B200"
	case w["B300"]:
		return "B300"
	case w["GB300"]:
		return "GB300"
	}
	return ""
}

var profRE = regexp.MustCompile(`^\dg\.(\d+)gb$`)

// migFor picks the smallest documented profile whose memory holds the pod's peak FB use (MiB; 0: unknown) and says how many
// the guide lists on one GPU. ok false: the model is not documented as MIG-capable, or no profile below the whole GPU is big enough.
func migFor(model string, peakMiB float64) (profile, note string, ok bool) {
	for _, p := range migTables[migKey(model)] {
		gb, _ := strconv.Atoi(profRE.FindStringSubmatch(p.name)[1])
		if peakMiB > float64(gb)*1024*0.9 { // the size in a profile name is rounded: 10% headroom
			continue
		}
		note = fmt.Sprintf("up to %d per GPU", p.n)
		if peakMiB == 0 {
			note += "; check memory"
		}
		return p.name, note, true
	}
	return "", "", false
}

type gpuDev struct {
	host, model, idx string
	pods             [][2]string // candidate namespace/pod pairs from the labels
	p95, avg, mem    float64
}

// buildGPUSharing finds GPUs held whole by one pod that stay under the thresholds. Anything it cannot do is one warning line.
func buildGPUSharing(ctx context.Context, s promSource, nodes []report.Node, pods []report.Pod, fallback report.Prices, warn io.Writer) *gpuSharing {
	if !slices.ContainsFunc(nodes, func(n report.Node) bool { return n.GPU > 0 }) {
		return nil
	}
	skip := func(why string) *gpuSharing {
		fmt.Fprintf(warn, "phrontis: no GPU sharing advice: %s\n", why)
		return nil
	}
	qp, qa, qm := s.gpuQueries()
	p95, err := s.queryLabels(ctx, qp)
	if err != nil {
		return skip(err.Error())
	}
	if len(p95) == 0 {
		return skip(gpuNoDCGM)
	}
	avg, err := s.queryLabels(ctx, qa)
	if err != nil {
		return skip(err.Error())
	}
	mem, err := s.queryLabels(ctx, qm)
	if err != nil {
		return skip(err.Error())
	}
	devs := map[string]*gpuDev{}
	fold := func(series []promSample, set func(*gpuDev, float64)) {
		for _, x := range series {
			id := x.labels["UUID"]
			if id == "" {
				continue
			}
			d := devs[id]
			if d == nil {
				d = &gpuDev{host: x.labels["Hostname"], model: x.labels["modelName"], idx: x.labels["gpu"]}
				devs[id] = d
			}
			// exported_pod is the workload; with it, pod is the exporter's own pod and is ignored.
			pr := [2]string{x.labels["exported_namespace"], x.labels["exported_pod"]}
			if pr[1] == "" {
				pr = [2]string{x.labels["namespace"], x.labels["pod"]}
			}
			if pr[1] != "" && !slices.Contains(d.pods, pr) {
				d.pods = append(d.pods, pr)
			}
			set(d, x.val)
		}
	}
	// A GPU that several pods used over the window gets the highest figure of its series: the safe side.
	fold(p95, func(d *gpuDev, v float64) { d.p95 = max(d.p95, v) })
	fold(avg, func(d *gpuDev, v float64) { d.avg = max(d.avg, v) })
	fold(mem, func(d *gpuDev, v float64) { d.mem = max(d.mem, v) })

	nodeGPU, nodeDevs := map[string]int64{}, map[string]int64{}
	for _, n := range nodes {
		nodeGPU[n.Name] = n.GPU
	}
	for _, d := range devs {
		nodeDevs[d.host]++
	}
	type gp struct {
		pod  report.Pod
		gpus int64
	}
	onNode := map[string]map[[2]string]gp{} // pods that request GPUs, by node
	for _, p := range pods {
		var n int64
		for _, c := range p.Containers {
			n += c.GPU
		}
		if n > 0 {
			if onNode[p.Node] == nil {
				onNode[p.Node] = map[[2]string]gp{}
			}
			onNode[p.Node][[2]string{p.Namespace, p.Name}] = gp{p, n}
		}
	}
	unit := report.GPUUnitMonthly(nodes, fallback)
	out := &gpuSharing{Window: report.SpanText(s.history), Basis: "estimate"}
	for _, d := range devs {
		// A node that declares more units than DCGM has devices is already shared (time-slicing or MIG): say nothing.
		if nodeGPU[d.host] == 0 || nodeGPU[d.host] != nodeDevs[d.host] || d.p95 >= gpuP95Max || d.avg >= gpuAvgMax {
			continue
		}
		var holders []gp
		for _, k := range d.pods {
			if g, ok := onNode[d.host][k]; ok {
				holders = append(holders, g)
			}
		}
		if len(holders) == 0 && len(onNode[d.host]) == 1 { // no usable label: the one pod of a node whose every GPU it requests
			for _, g := range onNode[d.host] {
				if g.gpus == nodeDevs[d.host] {
					holders = append(holders, g)
				}
			}
		}
		if len(holders) != 1 {
			continue
		}
		h := holders[0].pod
		rep := gpuMaxSlices
		if d.p95 > 0 {
			rep = min(max(int(math.Floor(gpuP95Max/d.p95)), 2), gpuMaxSlices)
		}
		row := gpuShareRow{Node: d.host, GPU: d.idx, Model: d.model, Namespace: h.Namespace, Workload: h.Workload,
			AvgPct: d.avg, P95Pct: d.p95, Replicas: rep, Saving: unit[d.host] * (1 - 1/float64(rep))}
		row.MIGProfile, row.MIGNote, _ = migFor(d.model, d.mem)
		out.Rows = append(out.Rows, row)
		out.Saving += row.Saving
	}
	if len(out.Rows) == 0 {
		return nil
	}
	slices.SortFunc(out.Rows, func(a, b gpuShareRow) int {
		return cmp.Or(cmp.Compare(b.Saving, a.Saving), cmp.Compare(a.Node, b.Node), cmp.Compare(a.GPU, b.GPU))
	})
	return out
}

// timeSlicingSnippet is the NVIDIA k8s-device-plugin config (https://github.com/NVIDIA/k8s-device-plugin, "Shared Access to GPUs
// with CUDA Time-Slicing"). Text to copy; Phrontis applies nothing.
func timeSlicingSnippet(replicas int) string {
	return fmt.Sprintf("version: v1\nsharing:\n  timeSlicing:\n    resources:\n    - name: nvidia.com/gpu\n      replicas: %d\n", replicas)
}

func renderGPUSharing(out io.Writer, g *gpuSharing) {
	if g == nil {
		return
	}
	fmt.Fprintf(out, "\nGPU SHARING, ESTIMATE (not in the cluster total)\n%d GPUs busy under %.0f%% for %s · %.2f/month less if shared\n",
		len(g.Rows), gpuP95Max, g.Window, g.Saving)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NODE\tGPU\tMODEL\tWORKLOAD\tNAMESPACE\tAVG\tP95\tSHARE\tSAVING/MONTH")
	var reps []int
	for _, r := range g.Rows {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%.0f%%\t%.0f%%\t%d replicas\t%.2f\n", r.Node, r.GPU, r.Model, r.Workload, r.Namespace, r.AvgPct, r.P95Pct, r.Replicas, r.Saving)
		if !slices.Contains(reps, r.Replicas) {
			reps = append(reps, r.Replicas)
		}
	}
	w.Flush()
	slices.Sort(reps)
	for _, n := range reps {
		fmt.Fprintf(out, "\nNVIDIA device plugin config for %d replicas (copy it; nothing is applied):\n%s", n, timeSlicingSnippet(n))
	}
	fmt.Fprintln(out, "\nTime-slicing gives no memory or fault isolation between pods.")
	for _, r := range g.Rows {
		if r.MIGProfile != "" {
			fmt.Fprintf(out, "MIG instead (isolated memory), %s GPU %s: profile %s, %s; with migStrategy mixed pods request nvidia.com/mig-%s.\n", r.Node, r.GPU, r.MIGProfile, r.MIGNote, r.MIGProfile)
		}
	}
}
