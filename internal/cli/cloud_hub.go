package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costoptimizationhub"
	hubtypes "github.com/aws/aws-sdk-go-v2/service/costoptimizationhub/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
)

// S90 (spec 046): AWS's own savings advice from Cost Optimization Hub, once a day in the agent's pass. One read,
// ListRecommendations for the agent's own account (https://docs.aws.amazon.com/cost-management/latest/userguide/coh-getting-started.html).
// The agent sends action, resource type, resource id, region, AWS's monthly estimate, two short type names, effort and restart.
// Never a tag, a name or free text beyond what matches the patterns below. It never buys or changes anything.

const (
	adviceMax      = 500
	advicePages    = 20
	adviceScanTime = 2 * time.Minute
)

// adviceItem must match store.AdviceItem. Saving is USD per month as AWS estimates it.
type adviceItem struct {
	Action, Type, ID, Region string
	Saving                   float64
	From, To                 string `json:",omitempty"`
	Effort                   string `json:",omitempty"`
	Restart                  string `json:",omitempty"` // yes, no or empty (unknown)
	Own                      bool   `json:",omitempty"` // a node or a PersistentVolume of this cluster: sent so the server hides it for every cluster of the org
}

// adviceReport is the Advice field of a sample; it must match store.AdviceReport. Complete: every page was read and nothing was cut, so
// the server may forget stored items that are no longer listed.
type adviceReport struct {
	Cloud    string `json:",omitempty"` // "azure"; empty is AWS
	Account  string
	Complete bool
	Items    []adviceItem
}

var (
	adviceActions = []string{"Rightsize", "Stop", "Upgrade", "PurchaseSavingsPlans", "PurchaseReservedInstances", "MigrateToGraviton", "Delete", "ScaleIn"}
	adviceTypes   = func() (s []string) {
		for _, t := range hubtypes.ResourceType("").Values() {
			s = append(s, string(t))
		}
		return s
	}()
	adviceEfforts = []string{"VeryLow", "Low", "Medium", "High", "VeryHigh"}
	adviceRegion  = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	adviceShort   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`) // an instance, volume or database type such as m5.xlarge, gp2, db.r5.large
	adviceARN     = regexp.MustCompile(`^arn:aws[a-z-]{0,10}:[a-z0-9-]{1,32}:[a-z0-9-]{0,32}:[0-9]{0,12}:[A-Za-z0-9:/._-]{1,200}$`)
	adviceSafeID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)
	adviceSimple  = map[string]*regexp.Regexp{
		"Ec2Instance": regexp.MustCompile(`^i-[0-9a-f]{8,17}$`),
		"EbsVolume":   regexp.MustCompile(`^vol-[0-9a-f]{8,17}$`),
		"NatGateway":  regexp.MustCompile(`^nat-[0-9a-f]{8,17}$`),
	}
	instanceID = regexp.MustCompile(`i-[0-9a-f]{8,17}$`)
	volumeID   = regexp.MustCompile(`vol-[0-9a-f]{8,17}$`)
)

// adviceID picks the id to send: the plain id of a type with a known shape; for the others the ARN, else a plain safe id. "" = drop.
func adviceID(typ, id, arn string) string {
	if re := adviceSimple[typ]; re != nil {
		if re.MatchString(id) {
			return id
		}
		return ""
	}
	if adviceARN.MatchString(arn) {
		return arn
	}
	if adviceSafeID.MatchString(id) {
		return id
	}
	return ""
}

func shortOrEmpty(s string) string {
	if adviceShort.MatchString(s) {
		return s
	}
	return ""
}

// clusterIDs are the AWS ids of this cluster's own nodes and volumes: what our own report already covers.
type clusterIDs struct{ Instances, Volumes map[string]bool }

// hubAPI is the seam for tests.
type hubAPI interface {
	Account(ctx context.Context) (string, error)
	// Recs reads every page (at most advicePages) for the account; whole is false when pages were left.
	Recs(ctx context.Context, account string) (recs []hubtypes.Recommendation, whole bool, err error)
}

// adviceScanner is what awsDaily asks once a day; nil means no advice.
type adviceScanner interface {
	scan(ctx context.Context, own func() (clusterIDs, error)) *adviceReport
}

type hubChecks struct {
	api hubAPI
	log io.Writer
}

// convert applies the rules of S90: only plain, known values go out; nodes and PV volumes of this cluster are marked Own (the server hides them).
func convert(recs []hubtypes.Recommendation, own clusterIDs) (items []adviceItem) {
	for _, r := range recs {
		act, typ := aws.ToString(r.ActionType), aws.ToString(r.CurrentResourceType)
		sv := aws.ToFloat64(r.EstimatedMonthlySavings)
		id := adviceID(typ, aws.ToString(r.ResourceId), aws.ToString(r.ResourceArn))
		if !slices.Contains(adviceActions, act) || !slices.Contains(adviceTypes, typ) || id == "" || !adviceRegion.MatchString(aws.ToString(r.Region)) ||
			aws.ToString(r.CurrencyCode) != "USD" || math.IsNaN(sv) || math.IsInf(sv, 0) || sv < 0 || sv > 1e9 {
			continue
		}
		if typ == "Ec2AutoScalingGroup" { // its name cannot be matched to a node: AWS scaling advice would count our own nodes again, so none is taken
			continue
		}
		it := adviceItem{Action: act, Type: typ, ID: id, Region: aws.ToString(r.Region), Saving: math.Round(sv*100) / 100,
			From: shortOrEmpty(aws.ToString(r.CurrentResourceSummary)), To: shortOrEmpty(aws.ToString(r.RecommendedResourceSummary))}
		if slices.Contains(adviceEfforts, aws.ToString(r.ImplementationEffort)) {
			it.Effort = aws.ToString(r.ImplementationEffort)
		}
		if r.RestartNeeded != nil {
			it.Restart = map[bool]string{true: "yes", false: "no"}[*r.RestartNeeded]
		}
		it.Own = (typ == "Ec2Instance" && own.Instances[id]) || (typ == "EbsVolume" && own.Volumes[id]) // our report covers nodes and PV volumes, in every action
		items = append(items, it)
	}
	return items
}

func (c hubChecks) scan(ctx context.Context, own func() (clusterIDs, error)) *adviceReport {
	ctx, cancel := context.WithTimeout(ctx, adviceScanTime)
	defer cancel()
	acct, err := c.api.Account(ctx)
	if err != nil || acct == "" {
		fmt.Fprintln(c.log, "phrontis agent: AWS advice: no account:", codeOf(err))
		return nil
	}
	ids, err := own()
	if err != nil { // without our own ids the same resource could be counted twice: skip today
		fmt.Fprintln(c.log, "phrontis agent: AWS advice: cannot list nodes and volumes:", err)
		return nil
	}
	recs, whole, err := c.api.Recs(ctx, acct)
	if err != nil {
		fmt.Fprintln(c.log, "phrontis agent: AWS advice:", codeOf(err)) // the code only, such as OptInRequiredException
		return nil
	}
	items := convert(recs, ids)
	slices.SortStableFunc(items, func(a, b adviceItem) int { return cmp.Compare(b.Saving, a.Saving) })
	if len(items) > adviceMax {
		items, whole = items[:adviceMax], false
	}
	fmt.Fprintf(c.log, "phrontis agent: AWS advice: %d items\n", len(items))
	return &adviceReport{Account: acct, Complete: whole, Items: items}
}

type sdkHub struct {
	hub *costoptimizationhub.Client
	sts *sts.Client
}

func (s sdkHub) Account(ctx context.Context) (string, error) {
	out, err := s.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Account), nil
}

func (s sdkHub) Recs(ctx context.Context, account string) (all []hubtypes.Recommendation, whole bool, err error) {
	in := &costoptimizationhub.ListRecommendationsInput{Filter: &hubtypes.Filter{AccountIds: []string{account}}}
	for range advicePages {
		out, err := s.hub.ListRecommendations(ctx, in)
		if err != nil {
			return nil, false, err
		}
		all = append(all, out.Items...)
		if out.NextToken == nil {
			return all, true, nil
		}
		in.NextToken = out.NextToken
	}
	return all, false, nil
}

// listClusterIDs reads the instance ids of the nodes and the EBS volume ids of the PersistentVolumes: the agent already lists both.
func listClusterIDs(ctx context.Context, cs kubernetes.Interface) (clusterIDs, error) {
	out := clusterIDs{Instances: map[string]bool{}, Volumes: map[string]bool{}}
	nodes, err := listPaged[corev1.Node](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().Nodes().List(ctx, o)
	}, metav1.ListOptions{})
	if err != nil {
		return out, err
	}
	for _, n := range nodes {
		if strings.HasPrefix(n.Spec.ProviderID, "aws://") {
			if id := instanceID.FindString(n.Spec.ProviderID); id != "" {
				out.Instances[id] = true
			}
		} else if strings.HasPrefix(n.Spec.ProviderID, "gce://") { // spec 048: the virtual machine
			if id := gcNodeID(n.Spec.ProviderID); id != "" {
				out.Instances[id] = true
			}
		} else if id := ociNodeID(n.Spec.ProviderID); id != "" { // spec 048: the instance OCID
			out.Instances[id] = true
		} else if strings.HasPrefix(n.Spec.ProviderID, "azure://") { // spec 048: the machine, or its scale set
			if id := azNodeID(n.Spec.ProviderID); id != "" {
				out.Instances[id] = true
			}
		}
	}
	pvs, err := listPaged[corev1.PersistentVolume](ctx, func(ctx context.Context, o metav1.ListOptions) (runtime.Object, error) {
		return cs.CoreV1().PersistentVolumes().List(ctx, o)
	}, metav1.ListOptions{})
	if err != nil {
		return out, err
	}
	for _, pv := range pvs {
		h := ""
		if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == ebsDriver {
			h = pv.Spec.CSI.VolumeHandle
		} else if pv.Spec.AWSElasticBlockStore != nil {
			h = pv.Spec.AWSElasticBlockStore.VolumeID
		}
		if id := volumeID.FindString(h); id != "" {
			out.Volumes[id] = true
		}
		if id := gcPVDisk(pv); id != "" {
			out.Volumes[id] = true
		}
		if id := azPVDisk(pv); id != "" {
			out.Volumes[id] = true
		}
		if id := ociPVVolume(pv); id != "" {
			out.Volumes[id] = true
		}
	}
	return out, nil
}
