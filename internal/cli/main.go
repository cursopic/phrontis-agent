// Package cli is the phrontis command (cmd/phrontis). It prints what a Kubernetes cluster costs per namespace and workload,
// how much of it sits idle, and which container requests to change.
// It is read-only: it only lists nodes, pods, deployments, replicasets, statefulsets, daemonsets, jobs, limit ranges, persistent volumes,
// storage classes, services and pod metrics.
// With --api it runs as the in-cluster agent instead and sends a sample to the API every --every (agent.go).
// Other builds may add subcommands through Commands and FromDB (below).
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	metrics "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/cursopic/phrontis/internal/perms"
	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

const sampleEvery = 30 * time.Second

// clock seams so tests can run a --window without waiting.
var (
	nowFn   = time.Now
	sleepFn = time.Sleep
)

// DefaultPrices are the flat rates the CLI defaults to and the API always uses.
var DefaultPrices = report.Prices{CPUHour: 0.03, GiBHour: 0.004}

func Main() {
	if len(os.Args) > 1 && os.Args[1] == "mcp" {
		if err := serveMCP(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "phrontis:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "permissions" {
		switch {
		case len(os.Args) == 2:
			perms.Text(os.Stdout)
		case os.Args[2] == "--md":
			perms.Markdown(os.Stdout)
		case os.Args[2] == "--json":
			os.Stdout.Write(perms.JSON())
		case os.Args[2] == "--aws-json":
			os.Stdout.Write(perms.AWSJSON())
		case os.Args[2] == "--azure-json":
			os.Stdout.Write(perms.AzureJSON())
		case os.Args[2] == "--gcp-json":
			os.Stdout.Write(perms.GCPJSON())
		case os.Args[2] == "--oci-json":
			os.Stdout.Write(perms.OCIJSON())
		default:
			fmt.Fprintln(os.Stderr, "usage: phrontis permissions [--md|--json|--aws-json|--azure-json|--gcp-json|--oci-json]")
			os.Exit(2)
		}
		return
	}
	for _, c := range Commands {
		if c.Match(os.Args[1:]) {
			if err := c.Run(os.Args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, c.Prefix, err)
				os.Exit(1)
			}
			return
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "predict" {
		if err := predict(os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, "phrontis:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "compare" {
		if err := compare(os.Stdout, os.Args[2], os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, "phrontis:", err)
			os.Exit(1)
		}
		return
	}
	var ctxs []string
	flag.Func("context", "kubeconfig context (default: current); several, comma-separated or repeated, print one report each (tables and --markdown), one after the other", func(v string) error {
		if v == "" { // a script's unset variable: the current context
			return nil
		}
		cs, err := parseList("context", v)
		for _, c := range cs {
			if !slices.Contains(ctxs, c) {
				ctxs = append(ctxs, c)
			}
		}
		return err
	})
	cpuHour := flag.Float64("cpu-hour", DefaultPrices.CPUHour, "price of one vCPU for one hour")
	gibHour := flag.Float64("gib-hour", DefaultPrices.GiBHour, "price of one GiB of memory for one hour")
	window := flag.Duration("window", 0, "sample usage every 30s for this long (0 = one sample)")
	asJSON := flag.Bool("json", false, "print the report as JSON (what web/ reads) instead of tables")
	flag.BoolVar(&asCSV, "csv", false, "print the recommendations as CSV (one row per container) instead of tables")
	flag.BoolVar(&asMD, "markdown", false, "print the recommendations as a Markdown table, with the columns of --csv, instead of tables")
	flag.IntVar(&topN, "top", 0, "list only the n recommendations with the largest saving (tables, --csv and --markdown; 0 = all)")
	flag.BoolVar(&shareIdle, "share-idle", false, "add to each namespace and workload its part of the idle cost, in proportion to its cost on each node (tables and --json)")
	flag.Func("namespace", "show only these namespaces, comma-separated or repeated (tables, --csv and --markdown)", func(v string) error {
		ns, err := parseList("namespace", v)
		onlyNS = append(onlyNS, ns...)
		return err
	})
	flag.Func("exclude-namespace", "leave these namespaces out, comma-separated or repeated; not with --namespace (tables, --csv and --markdown)", func(v string) error {
		ns, err := parseList("namespace", v)
		skipNS = append(skipNS, ns...)
		return err
	})
	cloud := flag.Bool("cloud-prices", true, "price nodes from public list prices (USD): fetches public price lists from AWS, Azure, Google Cloud and Oracle Cloud; no cluster data is sent; turn off with --cloud-prices=false (then flat --cpu-hour/--gib-hour prices)")
	api := flag.String("api", "", "agent mode: instead of a report, POST a sample every --every to this Phrontis API (key in $PHRONTIS_API_KEY)")
	metricsPort := flag.Int("metrics-port", 0, "agent mode: serve read-only Prometheus gauges (resource figures from the latest sample, no prices) at /metrics on this port; 0 = off")
	metricsHost := flag.String("metrics-host", "", "agent mode: address --metrics-port binds to (the pod IP, IPv4 or IPv6); empty = all addresses")
	metricsCluster := flag.String("metrics-cluster", "default", "agent mode: value of the cluster label on the metrics")
	sec := flag.Bool("security", false, "print configuration checks (privileged, host access, root, :latest, no limits) instead of the cost report")
	every := flag.Duration("every", time.Minute, "agent mode: time between samples")
	promURL := flag.String("prometheus", "", "read p95 CPU and peak memory over --history from this Prometheus (or Thanos, VictoriaMetrics, Mimir) instead of sampling")
	promTokenFile := flag.String("prometheus-token-file", "", "file with the bearer token for --prometheus (read from the file only, never printed)")
	promSelector := flag.String("prometheus-selector", "", `label matcher added as is to both --prometheus queries, e.g. 'cluster="prod"'`)
	history := flag.String("history", "7d", "span of --prometheus history, 1h to 30d (d = days)")
	var db *string
	if FromDB != nil { // --db exists only in the private build
		db = flag.String("db", "", "report from the samples the agent stored instead of the live cluster: app-role Postgres URL (cluster from $PHRONTIS_API_KEY)")
	}
	flag.Parse()
	err := checkFlags(*asJSON, *sec || *api != "")
	if err == nil && len(ctxs) > 1 && (*asJSON || asCSV || *sec || *api != "" || db != nil && *db != "") {
		err = errors.New("several contexts work only with the tables and --markdown")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "phrontis:", err)
		os.Exit(2)
	}
	if err == nil {
		err = setupProm(*promURL, *promTokenFile, *promSelector, *history, flagSet("history"), *window,
			*api != "" || *sec || db != nil && *db != "" || len(ctxs) > 1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "phrontis:", err)
		os.Exit(2)
	}
	kctx := strings.Join(ctxs, "") // the one context, or "" for the current one
	prices := report.Prices{CPUHour: *cpuHour, GiBHour: *gibHour}
	switch {
	case *sec:
		err = securityRun(os.Stdout, kctx)
	case *api != "":
		err = agent(kctx, *api, *every, *metricsHost, *metricsPort, *metricsCluster)
	case db != nil && *db != "":
		err = FromDB(os.Stdout, *db, prices, *window, *asJSON, *cloud, time.Now().UTC())
	default:
		pr := newPricer(*cloud)
		one := func(out io.Writer, kctx string) error { return run(out, kctx, prices, *window, *asJSON, pr) }
		if len(ctxs) > 1 {
			err = runEach(os.Stdout, os.Stderr, ctxs, one)
		} else {
			err = one(os.Stdout, kctx)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "phrontis:", err)
		os.Exit(1)
	}
}

// RestConfig reads the kubeconfig, or the pod's service account when there is none (in-cluster agent), and
// returns the context it resolved to: empty in-cluster.
func RestConfig(kctx string) (*rest.Config, string, error) {
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{CurrentContext: kctx})
	cfg, err := cc.ClientConfig()
	if err != nil {
		return nil, "", err
	}
	if kctx == "" {
		if raw, err := cc.RawConfig(); err == nil {
			kctx = raw.CurrentContext
		}
	}
	cfg.Timeout = 30 * time.Second // a dead cluster fails fast instead of hanging
	return cfg, kctx, nil
}

func clients(kctx string) (kubernetes.Interface, metrics.Interface, string, error) {
	cfg, kctx, err := RestConfig(kctx)
	if err != nil {
		return nil, nil, "", err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, nil, "", err
	}
	mc, err := metrics.NewForConfig(cfg)
	if err != nil {
		return nil, nil, "", err
	}
	return cs, mc, kctx, nil
}

// runEach writes one report per context under its name. A context that fails does not stop the others; its error is on warn and the returned one counts them.
func runEach(out, warn io.Writer, ctxs []string, report func(out io.Writer, kctx string) error) error {
	failed := 0
	for _, c := range ctxs {
		var b bytes.Buffer // a failed context leaves no heading or half a report
		if err := report(&b, c); err != nil {
			fmt.Fprintf(warn, "phrontis: context %s: %v\n", c, err)
			failed++
			continue
		}
		if _, err := fmt.Fprintf(out, "## %s\n\n%s\n", c, b.Bytes()); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d contexts failed", failed, len(ctxs))
	}
	return nil
}

func run(out io.Writer, kctx string, prices report.Prices, window time.Duration, asJSON bool, pr pricer) error {
	cs, mc, kctx, err := clients(kctx)
	if err != nil {
		return err
	}
	nodes, pods, keys, vols, lbs, pdbs, samples, err := collect(context.Background(), cs, mc, window)
	if err != nil {
		return err
	}
	s := snapshot{kctx, nodes, pods, keys, vols, lbs, samples, window, false, pdbs, nil, nil, nil, nil}
	if prom != nil {
		if s.samples, err = prom.applyHistory(context.Background(), s.pods); err != nil {
			return err
		}
		s.window, s.windowed = prom.history, true
	}
	s.hpas = listHPAs(context.Background(), cs, os.Stderr)
	s.limitRanges = listLimitRanges(context.Background(), cs, os.Stderr)
	s.quotas = listQuotas(context.Background(), cs, os.Stderr)
	return output(context.Background(), out, s, prices, pr, asJSON, time.Now().UTC())
}

// Command is a subcommand another build adds; Prefix starts its error line.
type Command struct {
	Match  func(args []string) bool
	Run    func(args []string) error
	Prefix string
}

// Commands and FromDB are empty in the public build; another build can fill them in. FromDB non-nil adds the --db flag.
var (
	Commands []Command
	FromDB   func(out io.Writer, dbURL string, prices report.Prices, window time.Duration, asJSON, cloud bool, now time.Time) error
)

// Pricer prices nodes; NewPricer is its one shared client (nil without cloud).
type Pricer = pricer

func NewPricer(cloud bool) Pricer { return newPricer(cloud) }

// Sample is the POST /v1/samples body.
type Sample = sample

// ReportStored writes the report of usage the agent stored: CPU sized on its p95, memory on its peak over window.
func ReportStored(ctx context.Context, out io.Writer, label string, nodes []report.Node, pods []report.Pod, keys map[string]pricing.Key,
	vols []report.Volume, lbs []report.LoadBalancer, samples int, window time.Duration, pdbs []report.PDB, hpas []report.HPA, quotas []report.Quota,
	prices report.Prices, pr Pricer, asJSON bool, now time.Time, leaks []report.Leaked) error {
	return output(ctx, out, snapshot{label, nodes, pods, keys, vols, lbs, samples, window, true, pdbs, hpas, nil, leaks, quotas}, prices, pr, asJSON, now)
}

// Cost is the report's cost for one stored sample: nodes priced as the report prices them (priceNodes), then
// report.Build, and where each node's price came from. The daily alert check (P62) uses it so its numbers match the report.
func Cost(ctx context.Context, pr Pricer, nodes []report.Node, pods []report.Pod, keys map[string]pricing.Key) (report.Report, []NodePrice) {
	np := priceNodes(ctx, pr, nodes, keys, DefaultPrices, io.Discard)
	deriveFamily(nodes, keys) // as assemble does, so GPU nodes split CPU, memory and GPU the same way as in the report
	return report.Build(nodes, pods, DefaultPrices), np
}

// snapshot is what a report is built from; window is the span the usage covers; windowed means usage is p95 CPU / peak memory over stored samples, not a live peak.
type snapshot struct {
	kctx        string
	nodes       []report.Node
	pods        []report.Pod
	keys        map[string]pricing.Key
	volumes     []report.Volume
	lbs         []report.LoadBalancer
	samples     int
	window      time.Duration
	windowed    bool
	pdbs        []report.PDB
	hpas        []report.HPA                       // stored reports: the latest sample's (#229)
	limitRanges map[string][]corev1.LimitRangeItem // by namespace; live reports only
	leaks       []report.Leaked                    // stored reports: containers with a leak (spec 039)
	quotas      []report.Quota                     // live reports only (spec 056)
}

// newPricer is the one client a process shares (nil without --cloud-prices): its in-memory region cache lives as long as it does.
func newPricer(cloud bool) pricer {
	if !cloud {
		return nil
	}
	c := &pricing.Client{GCPKey: strings.TrimSpace(os.Getenv("PHRONTIS_GCP_API_KEY"))}
	if d, err := os.UserCacheDir(); err == nil {
		c.CacheDir = filepath.Join(d, "phrontis")
	}
	return c
}

// asCSV, asMD, topN and shareIdle are --csv, --markdown, --top and --share-idle; package variables so the private build's --db path (FromDB) honours them without a new parameter.
var (
	asCSV, asMD, shareIdle bool
	topN                   int
)

// checkFlags rejects flags that cannot be used together; noRecs means --security or --api, which print no recommendations.
func checkFlags(asJSON, noRecs bool) error {
	switch {
	case asJSON && asCSV || asJSON && asMD || asCSV && asMD:
		return errors.New("use only one of --json, --csv and --markdown")
	case topN < 0:
		return errors.New("--top must not be negative")
	case shareIdle && (asCSV || asMD || noRecs):
		return errors.New("--share-idle works only with the tables and --json")
	case len(onlyNS) > 0 && len(skipNS) > 0:
		return errors.New("use only one of --namespace and --exclude-namespace")
	case (asJSON || noRecs) && (len(onlyNS) > 0 || len(skipNS) > 0 || topN > 0), noRecs && asMD:
		return errors.New("--namespace, --exclude-namespace, --top and --markdown do not work with --json, --security or --api")
	}
	return nil
}

// top keeps the first topN recommendations: report.Build sorts them by saving, largest first.
func top(recs []report.Rec) []report.Rec {
	if topN > 0 && topN < len(recs) {
		return recs[:topN]
	}
	return recs
}

// onlyNS is --namespace and skipNS --exclude-namespace; both empty show every namespace. The figures are computed on the whole cluster first, so a namespace costs the same with or without them.
var onlyNS, skipNS []string

func parseList(what, v string) ([]string, error) {
	var l []string
	for _, n := range strings.Split(v, ",") {
		if n = strings.TrimSpace(n); n == "" {
			return nil, fmt.Errorf("empty %s name", what)
		}
		l = append(l, n)
	}
	return l, nil
}

// filterNamespaces keeps the rows of the namespaces in only, or drops those in skip. One without running pods is an error, and so is dropping them all: neither must read as "nothing to save".
func filterNamespaces(r *report.Report, only, skip []string) error {
	if len(only)+len(skip) == 0 {
		return nil
	}
	for _, n := range slices.Concat(only, skip) {
		if !slices.ContainsFunc(r.Namespaces, func(l report.Line) bool { return l.Namespace == n }) {
			return fmt.Errorf("namespace %q has no pods in this report", n)
		}
	}
	out := func(ns string) bool { return len(only) > 0 && !slices.Contains(only, ns) || slices.Contains(skip, ns) }
	other := func(l report.Line) bool { return out(l.Namespace) }
	r.Namespaces = slices.DeleteFunc(r.Namespaces, other)
	if len(r.Namespaces) == 0 {
		return errors.New("--exclude-namespace leaves out every namespace")
	}
	r.Workloads = slices.DeleteFunc(r.Workloads, other)
	r.Recs = slices.DeleteFunc(r.Recs, func(x report.Rec) bool { return out(x.Namespace) })
	r.Risks = slices.DeleteFunc(r.Risks, func(x report.Risk) bool { return out(x.Namespace) })
	return nil
}

func output(ctx context.Context, out io.Writer, s snapshot, prices report.Prices, pr pricer, asJSON bool, now time.Time) error {
	e := assemble(ctx, s, prices, pr, os.Stderr, now)
	if shareIdle {
		e.ShareIdle()
	}
	if asJSON {
		return writeJSON(out, e)
	}
	if err := filterNamespaces(&e.Report, onlyNS, skipNS); err != nil {
		return err
	}
	if asCSV || asMD {
		recs, body := top(e.Recs), report.CSV
		if asMD {
			body = report.Markdown
		}
		if n := len(e.Recs) - len(recs); n > 0 { // on stderr, so stdout stays only the rows
			fmt.Fprintf(os.Stderr, "phrontis: %d more recommendation(s) with a smaller saving not shown (--top %d)\n", n, topN)
		}
		_, err := out.Write(body(recs))
		return err
	}
	render(out, e.Report, prices, e.NodePrices, s.samples, s.window, s.windowed)
	if len(e.PricesAdjusted) > 0 {
		fmt.Fprintf(out, "prices   adjusted (%s): the figures above are estimates, not an invoice\n", strings.Join(e.PricesAdjusted, ", "))
	}
	renderRisks(out, e.Risks)
	if names, what := onlyNS, "only"; len(onlyNS)+len(skipNS) > 0 {
		if len(skipNS) > 0 {
			names, what = skipNS, "without"
		}
		fmt.Fprintf(out, "\n%s namespaces %s; the cluster line covers the whole cluster, and the storage, load balancer, spot, node, eviction and abandoned-workload checks are left out\n",
			what, strings.Join(names, ", "))
		return nil
	}
	renderStorage(out, e.Storage)
	renderLoadBalancers(out, e.LoadBalancers)
	renderNetwork(out, e.Network, report.SpanText(s.window))
	renderGPUSharing(out, e.GPUSharing)
	renderSpot(out, e.Spot)
	renderKarpenter(out, e.NodePool)
	renderConsolidation(out, e.Consolidation)
	renderUnevictable(out, e.Unevictable)
	renderAbandoned(out, e.Abandoned)
	return nil
}

// assemble prices a snapshot (pr nil: flat prices only) into the report that both the tables and --json show.
func assemble(ctx context.Context, s snapshot, prices report.Prices, pr pricer, warn io.Writer, at time.Time) export {
	var seen bytes.Buffer // the same lines go into the JSON, so a flat-price fallback is visible to API readers
	warn = io.MultiWriter(warn, &seen)
	np := priceNodes(ctx, pr, s.nodes, s.keys, prices, warn)
	deriveFamily(s.nodes, s.keys)
	r := report.Build(s.nodes, s.pods, prices)
	r.Risks = report.Risks(s.pods, s.hpas)
	report.MarkHPA(r.Recs, s.hpas)
	report.MarkLimitRanges(r.Recs, s.limitRanges)
	report.MarkQuotas(r.Recs, s.quotas)
	r.Risks = report.AddLeaks(r.Risks, r.Recs, s.leaks)
	report.ExplainAll(r.Recs, s.windowed, s.window)
	listed, unlisted := map[string]bool{}, 0
	for _, n := range s.nodes {
		listed[n.Name] = true
	}
	for _, p := range s.pods {
		if !listed[p.Node] {
			unlisted++
		}
	}
	if unlisted > 0 { // spec 001: they are charged flat, so namespaces + idle exceed the cluster total by their cost
		fmt.Fprintf(warn, "phrontis: %d pod(s) on nodes missing from the node list are costed at flat prices, on top of the cluster total\n", unlisted)
	}
	st := report.BuildStorage(s.volumes, ebsPrices(ctx, pr, s.volumes, s.keys, warn))
	lbp := lbPrices(ctx, pr, s.lbs, s.keys, warn)
	lb := report.BuildLoadBalancers(s.lbs, lbp)
	pool := report.BuildNodePool(s.pods, r.Recs, nodeOffers(ctx, pr, s.keys, warn), r.Monthly-report.GPUNodesMonthly(s.nodes, prices))
	var kp *karpenter
	if pool.Type != "" {
		if y, err := nodePoolYAML(pool); err != nil {
			fmt.Fprintf(warn, "phrontis: no NodePool YAML: %v; skipping the Karpenter section\n", err)
		} else {
			kp = &karpenter{pool, y}
		}
	}
	var warnings []string
	if seen.Len() > 0 {
		warnings = strings.Split(strings.TrimSpace(seen.String()), "\n")
	}
	e := export{r, s.kctx, prices, np, s.samples, s.window.String(), basis(s.windowed), at, st, lb, report.BuildIdleLBs(s.lbs, lbp), kp, warnings, buildSpot(ctx, pr, s, r), report.BuildSecurity(s.pods), nil, nil, nil, nil, nil, nil, nil}
	if prom != nil { // spec 040: only a live --prometheus report; prom is nil in every other mode
		e.Network = buildNetwork(ctx, *prom, pr, s.keys, s.pods, warn)
		e.GPUSharing = buildGPUSharing(ctx, *prom, s.nodes, s.pods, prices, warn)
	}
	e.Consolidation = report.BuildConsolidation(flatPriced(s.nodes, prices), s.pods, s.pdbs)
	e.Unevictable = report.BuildUnevictable(flatPriced(s.nodes, prices), s.pods, s.pdbs)
	e.Abandoned = report.BuildAbandoned(s.pods, r.Workloads) // nil unless pods carry a Window's CPU stats
	e.CheaperRegion = buildCheaperRegion(ctx, pr, s.keys, warn)
	if a, ok := pr.(*adjusted); ok {
		e.PricesAdjusted = a.labels()
	}
	return e
}

// export is the --json document; its field names are the contract web/src/report.ts reads.
type export struct {
	report.Report
	Context        string
	Prices         report.Prices // the flat rates; nodes listed in NodePrices with another Source were priced individually
	NodePrices     []NodePrice
	Samples        int
	Window         string
	Basis          string // what usage means: "peak" or "p95 CPU, peak memory"
	At             time.Time
	Storage        report.Storage        // PersistentVolumes by namespace, billed per GiB; separate from the compute figures above
	LoadBalancers  report.LoadBalancers  // hourly charge only; separate from the compute figures above
	IdleLBs        *report.IdleLBs       `json:",omitempty"` // S88: load balancers with no Ready pod behind them (already inside LoadBalancers); absent when none
	NodePool       *karpenter            `json:",omitempty"` // simulated Karpenter NodePool; absent without a single AWS region's prices
	Warnings       []string              `json:",omitempty"` // why prices fell back to "flat" (lookup failed or timed out); absent when none did
	Spot           *spotReport           `json:",omitempty"` // which workloads can run on spot and what it saves; absent when there are no workloads
	Security       report.SecurityReport // configuration checks, not a vulnerability scan (spec 023)
	Consolidation  *report.Consolidation `json:",omitempty"` // S29: nodes that could be emptied; absent with fewer than 2 nodes
	Abandoned      *report.Abandoned     `json:",omitempty"` // S27: idle workloads; absent without a usage window or when none is idle
	PricesAdjusted []string              `json:",omitempty"` // S23: the org's discounts that changed node prices, e.g. "aws -10%"; absent when none applied
	Unevictable    *report.Unevictable   `json:",omitempty"` // S26: pods that block consolidation; absent when none do
	Network        []networkEgress       `json:",omitempty"` // spec 040: outbound traffic per namespace, an upper bound, in no total; absent without --prometheus or on a non-AWS cluster
	CheaperRegion  []report.RegionMove   `json:",omitempty"` // S100: node types cheaper in another region of the same jurisdiction; absent when none or without cloud prices
	GPUSharing     *gpuSharing           `json:",omitempty"` // spec 049: GPUs held whole by one pod and busy under 30%; absent without --prometheus, without GPUs or without DCGM series
}

// karpenter is the simulation plus the NodePool manifest built from it (built once, shown by both the CLI and the dashboard).
type karpenter struct {
	report.NodePool
	YAML string
}

func writeJSON(out io.Writer, e export) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(e)
}
