package cli

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cursopic/phrontis/internal/mcp"
	"github.com/cursopic/phrontis/internal/report"
)

// toolPrivacyLine ends every MCP tool description (Legal lead, spec agent-skill-2026-12: use verbatim).
const toolPrivacyLine = "Read-only. Returns data about your cluster to your AI agent and its model provider. In local mode Phrontis receives nothing."

// signupHint follows the first answer of an MCP session, once. The link is the product's sign-up page (the dashboard, GitHub
// sign-in with no card) with the utm_source that reaches the sign_up event.
const signupHint = "Sign up free to keep history and see real waste over 14 days: " + defaultAppURL + "/?utm_source=agent-skill"

// minSavingWindow: with less usage history than this, no tool gives a saving figure.
const minSavingWindow = 7 * 24 * time.Hour

// money turns the report's USD into the unit the tools show; eurPerUsd 0 keeps US dollars.
type money struct{ eurPerUsd float64 }

func (m money) cur() string {
	if m.eurPerUsd > 0 {
		return "EUR"
	}
	return "USD"
}
func (m money) of(usd float64) float64 {
	if m.eurPerUsd > 0 {
		return usd * m.eurPerUsd
	}
	return usd
}
func (m money) ptr(usd float64) *float64 { v := m.of(usd); return &v }

// dataWindow says how much usage history a report rests on.
type dataWindow struct {
	Text    string  // "based on 14 days of samples", or "one moment, not weeks of usage"
	Days    float64 // 0 for a live snapshot
	Samples int
	Enough  bool // at least minSavingWindow: saving figures may be given
}

func windowOf(e export) dataWindow {
	d, err := time.ParseDuration(e.Window)
	w := dataWindow{Samples: e.Samples, Days: d.Hours() / 24, Enough: err == nil && d >= minSavingWindow}
	switch {
	case err != nil || d <= 0:
		w.Days, w.Text = 0, "one moment, not weeks of usage"
	case w.Enough:
		w.Text = "based on " + report.SpanText(d) + " of samples"
	default:
		w.Text = "based on " + report.SpanText(d) + " of samples, less than 7 days"
	}
	return w
}

func (w dataWindow) note() string {
	if w.Enough {
		return ""
	}
	return "Less than 7 days of data: no saving figure is given. MonthlyCost is what the item costs now, not what you would save."
}

// recCaveats lists why a recommendation is not a plain safe cut; none means it is.
func recCaveats(r report.Rec) []string {
	var c []string
	add := func(on bool, s string) {
		if on {
			c = append(c, s)
		}
	}
	add(r.Throttled, "CPU is throttled: the limit must rise too")
	add(r.OOMKilled, "last restart was an OOM kill")
	add(r.MemGrowing, "memory is still growing, a larger request may hide a leak")
	add(r.HPA != nil, "an HPA scales this workload, so a request change can move its replica count")
	add(r.Injected, "an injected sidecar: no patch and no PR")
	add(r.LimitRange, "the namespace LimitRange rejects the recommended size")
	add(r.QuotaBlocked, "the namespace ResourceQuota leaves no room")
	return c
}

func overCause(r report.Rec) string {
	cpu, mem := r.Request.MilliCPU > r.Recommended.MilliCPU, r.Request.MemBytes > r.Recommended.MemBytes
	switch {
	case cpu && mem:
		return "over-requested CPU and memory"
	case cpu:
		return "over-requested CPU"
	case mem:
		return "over-requested memory"
	}
	return "over-requested"
}

func sizeText(x report.Resources) string {
	return fmt.Sprintf("%dm CPU, %dMi memory", x.MilliCPU, x.MemBytes>>20)
}

// leak is one line of waste_report.
type leak struct {
	Rank          int
	Cause         string
	Where         string
	Detail        string
	Caveats       []string `json:",omitempty"`
	MonthlyCost   *float64 `json:",omitempty"` // what the item costs now per month
	MonthlySaving *float64 `json:",omitempty"` // absent with less than 7 days of data
}

type wasteReport struct {
	Currency       string
	Window         string
	Samples        int
	Days           float64
	Note           string `json:",omitempty"`
	Leaks          []leak
	NotCovered     []string `json:",omitempty"`
	Overlap        string
	ClusterMonthly float64
}

// buildWaste ranks what the report already prices: rightsizing, idle nodes, spot, unclaimed volumes. It adds no math of its own;
// every figure is a field of the report the dashboard shows.
func buildWaste(e export, m money) wasteReport {
	w := windowOf(e)
	type cand struct {
		saving float64
		l      leak
	}
	var cs []cand
	add := func(saving, cost float64, l leak) {
		if cost > 0 {
			l.MonthlyCost = m.ptr(cost)
		}
		if w.Enough {
			l.MonthlySaving = m.ptr(saving)
		}
		cs = append(cs, cand{saving, l})
	}
	for _, r := range e.Recs {
		if r.MonthlySaving <= 0 {
			continue
		}
		add(r.MonthlySaving, r.MonthlyCost, leak{Cause: overCause(r), Where: r.Namespace + "/" + r.Workload + "/" + r.Container,
			Detail: fmt.Sprintf("requests %s; recommended %s. %s", sizeText(r.Request), sizeText(r.Recommended), r.Explanation), Caveats: recCaveats(r)})
	}
	if c := e.Consolidation; c != nil {
		for _, v := range c.Verdicts {
			if v.Empty && v.Monthly > 0 {
				add(v.Monthly, v.Monthly, leak{Cause: "idle node", Where: "node " + v.Node,
					Detail: fmt.Sprintf("its pods fit on %s; an estimate that ignores affinity, taints and node selectors", strings.Join(v.To, ", "))})
			}
		}
	}
	if s := e.Spot; s != nil && s.Priced {
		for _, l := range s.Workloads {
			if l.Saving > 0 {
				add(l.Saving, l.Monthly, leak{Cause: "no spot", Where: l.Namespace + "/" + l.Workload,
					Detail: "runs on-demand and is judged safe to run on spot. " + s.Note})
			}
		}
	}
	for _, v := range e.Storage.Unbound {
		if v.Monthly > 0 {
			add(v.Monthly, v.Monthly, leak{Cause: "unattached disk", Where: "volume " + v.Name,
				Detail: fmt.Sprintf("%.0f GiB, class %q, no claim uses it", v.GiB, v.Class)})
		}
	}
	slices.SortStableFunc(cs, func(a, b cand) int {
		switch {
		case a.saving > b.saving:
			return -1
		case a.saving < b.saving:
			return 1
		}
		return strings.Compare(a.l.Where, b.l.Where)
	})
	out := wasteReport{Currency: m.cur(), Window: w.Text, Samples: w.Samples, Days: w.Days, Note: w.note(), Leaks: []leak{},
		Overlap: "Items can overlap (a rightsized workload may sit on an idle node). Do not add them up.", ClusterMonthly: m.of(e.Monthly)}
	for i, c := range cs {
		if i == 10 {
			break
		}
		c.l.Rank = i + 1
		out.Leaks = append(out.Leaks, c.l)
	}
	if e.Spot == nil || !e.Spot.Priced {
		out.NotCovered = append(out.NotCovered, "no spot: no spot prices available (local mode fetches no price lists unless --cloud-prices is set)")
	}
	if e.Consolidation == nil {
		out.NotCovered = append(out.NotCovered, "idle nodes: needs at least 2 nodes")
	}
	if len(out.Leaks) == 0 {
		out.Note = strings.TrimSpace(out.Note + " No leak found in the data the report has.")
	}
	return out
}

func wasteReportTool(build func() (export, error), eurPerUsd float64) mcp.Tool {
	return mcp.Tool{Name: "waste_report",
		Description: "The top 10 money leaks per month, each with its cause (over-requested CPU or memory, idle node, no spot, unattached disk), what it costs now and the saving, with the data window (days of samples, or one moment in local mode). With less than 7 days of data it says so and gives no saving figure. Money is USD unless the server was started with --eur-per-usd. Read-only: nothing is applied.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
		Call: func(json.RawMessage) (any, error) {
			e, err := build()
			if err != nil {
				return nil, err
			}
			return buildWaste(e, money{eurPerUsd}), nil
		}}
}

type containerCost struct {
	Container, Workload string
	Request, Usage      report.Resources
	MonthlyCost         *float64 `json:",omitempty"`
}

type fix struct {
	Action        string
	Container     string
	Tool          string   // the tool that returns the patch
	MonthlySaving *float64 `json:",omitempty"` // absent with less than 7 days of data
}

type costExplanation struct {
	Scope           string
	Currency        string
	Window          string
	Note            string `json:",omitempty"`
	MonthlyCost     float64
	PercentOfNodes  float64 // display share (workload cost / all node cost x 100), not billing math
	Pods            int
	CPUUsedPercent  *float64 `json:",omitempty"` // of the request
	MemUsedPercent  *float64 `json:",omitempty"`
	Why             []string
	TopWorkloads    []report.Line `json:",omitempty"`
	Containers      []containerCost
	CheapestSafeFix *fix   `json:",omitempty"`
	NoFix           string `json:",omitempty"`
}

func explainCostTool(build func() (export, error), eurPerUsd float64) mcp.Tool {
	return mcp.Tool{Name: "explain_cost",
		Description: "Why a namespace or workload costs what it costs (its share of the node cost, requests against usage) and the cheapest safe fix (the biggest recommended request cut that is not throttled, OOM-killed, leaking, under an HPA, blocked by a LimitRange or quota). Give namespace, or workload (Kind/name, with namespace when the name is not unique). With less than 7 days of data it gives no saving figure. Money is USD unless the server was started with --eur-per-usd. Read-only: nothing is applied.",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
			"namespace": map[string]any{"type": "string", "description": "Namespace to explain"},
			"workload":  map[string]any{"type": "string", "description": "Kind/name, for example Deployment/api (or the bare name)"}}},
		Call: func(raw json.RawMessage) (any, error) {
			var a struct{ Namespace, Workload string }
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &a); err != nil {
					return nil, fmt.Errorf("invalid arguments: %w", err)
				}
			}
			if a.Namespace == "" && a.Workload == "" {
				return nil, fmt.Errorf("Give a namespace or a workload")
			}
			e, err := build()
			if err != nil {
				return nil, err
			}
			return explainCost(e, money{eurPerUsd}, a.Namespace, a.Workload)
		}}
}

func explainCost(e export, m money, ns, workload string) (*costExplanation, error) {
	w := windowOf(e)
	var line report.Line
	var recs []report.Rec
	var scope string
	var top []report.Line
	if workload == "" {
		i := slices.IndexFunc(e.Namespaces, func(l report.Line) bool { return l.Namespace == ns })
		if i < 0 {
			return nil, fmt.Errorf("No cost data for namespace %s", ns)
		}
		line, scope = e.Namespaces[i], "namespace "+ns
		for _, l := range e.Workloads {
			if l.Namespace == ns {
				top = append(top, l)
			}
		}
		slices.SortStableFunc(top, func(a, b report.Line) int {
			switch {
			case a.Monthly > b.Monthly:
				return -1
			case a.Monthly < b.Monthly:
				return 1
			}
			return 0
		})
		if len(top) > 5 {
			top = top[:5]
		}
		for _, r := range e.Recs {
			if r.Namespace == ns {
				recs = append(recs, r)
			}
		}
	} else {
		var hit []report.Line
		for _, l := range e.Workloads {
			_, name, _ := strings.Cut(l.Workload, "/")
			if (ns == "" || l.Namespace == ns) && (l.Workload == workload || name == workload) {
				hit = append(hit, l)
			}
		}
		switch len(hit) {
		case 0:
			return nil, fmt.Errorf("No cost data for workload %s", workload)
		case 1:
		default:
			names := make([]string, len(hit))
			for i, l := range hit {
				names[i] = l.Namespace + " " + l.Workload
			}
			return nil, fmt.Errorf("%s is not unique (%s): give namespace and Kind/name", workload, strings.Join(names, "; "))
		}
		line = hit[0]
		scope = "workload " + line.Namespace + "/" + line.Workload
		for _, r := range e.Recs {
			if r.Namespace == line.Namespace && r.Workload == line.Workload {
				recs = append(recs, r)
			}
		}
	}
	x := &costExplanation{Scope: scope, Currency: m.cur(), Window: w.Text, Note: w.note(), MonthlyCost: m.of(line.Monthly), Pods: line.Pods,
		CPUUsedPercent: line.CPUPct, MemUsedPercent: line.MemPct, Containers: []containerCost{}}
	if e.Monthly > 0 {
		x.PercentOfNodes = line.Monthly / e.Monthly * 100
	}
	for _, l := range top {
		l.Monthly = m.of(l.Monthly)
		x.TopWorkloads = append(x.TopWorkloads, l)
	}
	unit := map[string]string{"USD": "$", "EUR": "€"}[m.cur()]
	x.Why = append(x.Why, fmt.Sprintf("%s costs %s%.2f a month over %d pod(s): %.1f%% of what the nodes cost (%s%.2f).", scope, unit, m.of(line.Monthly), line.Pods, x.PercentOfNodes, unit, m.of(e.Monthly)))
	x.Why = append(x.Why, "Each container is charged its request plus any usage above it, so a request nobody uses is paid in full.")
	if line.CPUPct != nil && line.MemPct != nil {
		x.Why = append(x.Why, fmt.Sprintf("Pods use %.0f%% of the CPU and %.0f%% of the memory they request (%s).", *line.CPUPct, *line.MemPct, w.Text))
	}
	var best *report.Rec
	var skipped []string
	for i := range recs {
		r := recs[i]
		x.Containers = append(x.Containers, containerCost{Container: r.Container, Workload: r.Workload, Request: r.Request, Usage: report.Resources{MilliCPU: r.CPUUsage, MemBytes: r.MemUsage}, MonthlyCost: m.ptr(r.MonthlyCost)})
		if r.MonthlySaving <= 0 {
			continue
		}
		if c := recCaveats(r); len(c) > 0 {
			skipped = append(skipped, fmt.Sprintf("%s/%s/%s: %s", r.Namespace, r.Workload, r.Container, strings.Join(c, "; ")))
			continue
		}
		if best == nil || r.MonthlySaving > best.MonthlySaving {
			best = &recs[i]
		}
	}
	if best != nil {
		f := &fix{Action: fmt.Sprintf("set requests of %s/%s from %s to %s", best.Namespace, best.Workload, sizeText(best.Request), sizeText(best.Recommended)), Container: best.Container, Tool: "patch"}
		if w.Enough {
			f.MonthlySaving = m.ptr(best.MonthlySaving)
		}
		x.CheapestSafeFix = f
		x.Why = append(x.Why, best.Explanation)
	} else if len(skipped) > 0 {
		x.NoFix = "No safe saving: " + strings.Join(skipped, " | ")
	} else {
		x.NoFix = "No saving found: requests are already close to usage."
	}
	return x, nil
}
