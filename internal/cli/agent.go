package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	metrics "k8s.io/metrics/pkg/client/clientset/versioned"

	"github.com/cursopic/phrontis/internal/pricing"
	"github.com/cursopic/phrontis/internal/report"
)

// sample is the POST /v1/samples body; it must match store.Sample (TestAgentShips decodes it strictly).
type sample struct {
	Nodes         []report.Node
	Pods          []report.Pod
	Keys          map[string]pricing.Key
	Volumes       []report.Volume
	LoadBalancers []report.LoadBalancer
	PDBs          []report.PDB
	Pending       []report.PendingPod `json:",omitempty"` // S87: omitted when none; an API without the field refuses a sample that has them
	HPAs          []report.HPA        `json:",omitempty"` // omitted when none, so an API older than #229 still takes the sample
	Quotas        []report.Quota      `json:",omitempty"` // spec 056: same, so an API older than #609 still takes the sample

	WorkloadController bool   `json:",omitempty"`
	ClusterUID         string `json:",omitempty"`

	Advice    *adviceReport  `json:",omitempty"` // S90: AWS Cost Optimization Hub advice, same conditions
	Anomalies *anomalyReport `json:",omitempty"` // S108: AWS cost anomalies, once a day and only when the customer turned the read on
	Idle      *idleReport    `json:",omitempty"` // S91: the daily idle checks of the AWS account, same conditions; an API without the field refuses it
	Cloud     *cloudStatus   `json:",omitempty"` // S89: the daily AWS test, only when the pod has an AWS role; an API without the field refuses it
}

var ErrBadKey = errors.New("the API rejected the key (401): check PHRONTIS_API_KEY")

// agent runs in the cluster: one sample every interval, POSTed to the API, until SIGTERM.
func agent(kctx, api string, every time.Duration, metricsHost string, metricsPort int, metricsCluster string) error {
	if every <= 0 {
		return errors.New("--every must be positive")
	}
	base, key, err := APITarget(api)
	if err != nil {
		return err
	}
	cs, mc, _, err := clients(kctx)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if metricsPort != 0 {
		agentMetrics = &metricsStore{cluster: metricsCluster}
		if err := serveMetrics(ctx, metricsHost, metricsPort, agentMetrics, os.Stderr); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "phrontis agent: sending a sample to %s every %s\n", base, every)
	return runAgent(ctx, cs, mc, base+"/v1/samples", key, every, &http.Client{Timeout: 30 * time.Second}, os.Stderr, newCloudDaily(ctx, os.Stderr))
}

// APITarget checks --api and $PHRONTIS_API_KEY and returns the base URL without a trailing slash.
func APITarget(api string) (base, key string, err error) {
	key = os.Getenv("PHRONTIS_API_KEY")
	if key == "" {
		return "", "", errors.New("--api needs the cluster's key in PHRONTIS_API_KEY")
	}
	u, err := url.Parse(api)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", fmt.Errorf("--api %q: want an http(s) base URL", api)
	}
	if u.Scheme == "http" {
		fmt.Fprintln(os.Stderr, "phrontis: warning: the API key travels over plain http")
	}
	return strings.TrimSuffix(api, "/"), key, nil
}

// runAgent ships until ctx ends. A failed sample is logged and dropped; only a rejected key stops it,
// so a wrong key shows up as a crash-looping pod instead of a quiet log.
// shortcut: samples taken while the API is down are lost; add a retry queue if gaps hide peaks.
// shortcut: one sample must fit the API's 8 MiB body or every tick gets 413; gzip or split it when a cluster outgrows that.
func runAgent(ctx context.Context, cs kubernetes.Interface, mc metrics.Interface, endpoint, key string, every time.Duration, hc *http.Client, log io.Writer, cloud *awsDaily) error {
	tick := time.NewTicker(every)
	defer tick.Stop()
	hpaWarn := &onceWriter{w: log}   // an old chart without HPA access would warn every tick
	quotaWarn := &onceWriter{w: log} // same for ResourceQuotas
	for {
		if err := shipOnce(ctx, cs, mc, endpoint, key, hc, log, hpaWarn, quotaWarn, cloud); errors.Is(err, ErrBadKey) {
			return err
		} else if err != nil && ctx.Err() == nil {
			fmt.Fprintln(log, "phrontis agent:", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func shipOnce(ctx context.Context, cs kubernetes.Interface, mc metrics.Interface, endpoint, key string, hc *http.Client, log, hpaWarn, quotaWarn io.Writer, cloud *awsDaily) error {
	nodes, pods, keys, vols, lbs, pdbs, _, err := collect(ctx, cs, mc, 0)
	if err != nil {
		return err
	}
	agentMetrics.update(nodes, pods)
	ctl, err := controllerRunning(ctx, cs)
	if err != nil {
		return err
	}
	s := sample{Nodes: nodes, Pods: pods, Keys: keys, Volumes: vols, LoadBalancers: lbs, PDBs: pdbs, WorkloadController: ctl,
		HPAs: listHPAs(ctx, cs, hpaWarn), Quotas: listQuotas(ctx, cs, quotaWarn), Pending: listPending(ctx, cs, log)}
	// The kube-system UID names the cluster (#134). Without it (say, the RBAC of an older chart) the sample still feeds
	// the report.
	if ns, err := cs.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{}); err == nil {
		s.ClusterUID = string(ns.UID)
	} else {
		fmt.Fprintln(log, "phrontis agent: no cluster UID in this sample, so the node policy cannot be checked against this cluster:", err)
	}
	s.Cloud = cloud.take(ctx)
	own := func() (clusterIDs, error) { return listClusterIDs(ctx, cs) }
	s.Idle = cloud.takeIdle(ctx, own)
	s.Advice = cloud.takeAdvice(ctx, own)
	s.Anomalies = cloud.takeAnomalies(ctx)
	err = PostJSON(ctx, hc, endpoint, key, s)
	cloud.shipped(err == nil)
	return err
}

// maxPending bounds the sample: a cluster with thousands of pending pods still sends the oldest 50.
const maxPending = 50

// listPending lists pods in phase Pending (a list on pods, which the agent already has). A failure is logged and the
// sample goes without them. shortcut: the workload is the pod's direct owner (a ReplicaSet, not its Deployment).
func listPending(ctx context.Context, cs kubernetes.Interface, log io.Writer) []report.PendingPod {
	list, err := listPaged[corev1.Pod](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Pods("").List(ctx, o)
	}, metav1.ListOptions{FieldSelector: "status.phase=Pending"})
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: no pending pods in this sample:", err)
		return nil
	}
	var out []report.PendingPod
	for _, p := range list {
		if p.Status.Phase != corev1.PodPending { // the selector does the work; this keeps a lax API or fake honest
			continue
		}
		// Only pods the scheduler could not place: a scheduled pod pulling an image or waiting on a volume is not short of nodes.
		since, unscheduled := p.CreationTimestamp.Time, false
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
				unscheduled = true
				if !c.LastTransitionTime.IsZero() {
					since = c.LastTransitionTime.Time
				}
			}
		}
		if !unscheduled {
			continue
		}
		wl, _ := workload(&p, nil)
		out = append(out, report.PendingPod{Namespace: p.Namespace, Name: p.Name, Workload: wl, Since: since.UTC()})
	}
	slices.SortFunc(out, func(a, b report.PendingPod) int { return a.Since.Compare(b.Since) })
	return out[:min(len(out), maxPending)]
}

// controllerRunning reports whether a ready pod labelled phrontis-autoscaler runs with --mode=apply, in any namespace
// (#129). It reads pods only, which the agent already lists.
func controllerRunning(ctx context.Context, cs kubernetes.Interface) (bool, error) {
	list, err := cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=phrontis-autoscaler"})
	if err != nil {
		return false, fmt.Errorf("list autoscaler pods: %w", err)
	}
	for _, p := range list.Items {
		apply := false
		for _, c := range p.Spec.Containers {
			apply = apply || slices.Contains(c.Args, "--mode=apply")
		}
		for _, c := range p.Status.Conditions {
			if apply && c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return true, nil
			}
		}
	}
	return false, nil
}

// PostJSON POSTs v with the cluster key; the API answers 202 when it stored it.
func PostJSON(ctx context.Context, hc *http.Client, endpoint, key string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16)) // drain so the connection is reused
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return ErrBadKey
	case resp.StatusCode != http.StatusAccepted:
		return fmt.Errorf("API answered %s", resp.Status)
	}
	return nil
}

// onceWriter passes the first write through and drops the rest.
type onceWriter struct {
	w    io.Writer
	done bool
}

func (o *onceWriter) Write(p []byte) (int, error) {
	if o.done {
		return len(p), nil
	}
	o.done = true
	return o.w.Write(p)
}
