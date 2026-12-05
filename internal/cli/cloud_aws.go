package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/computeoptimizer"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/aws-sdk-go-v2/service/costoptimizationhub"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/cursopic/phrontis/internal/perms"
)

// Spec 046: the agent reads AWS with the role the customer gave its service account (IRSA or EKS Pod Identity) and
// sends only the result of a daily test: which read groups work, and for a failed one the AWS error code. No message,
// ARN, account id or response body ever leaves the cluster. What to call comes from this file, never from the server.

// cloudGroup is one read of the test; Code is empty when it works.
type cloudGroup struct {
	Group string
	Code  string `json:",omitempty"`
}

// cloudStatus is the Cloud field of a sample; it must match store.CloudStatus.
type cloudStatus struct {
	Provider string
	Groups   []cloudGroup
}

// awsAPI makes the one cheap call of a group. It is the seam for tests: they swap in a fake.
type awsAPI interface {
	Probe(ctx context.Context, group string) error
}

var awsCode = regexp.MustCompile(`^[A-Za-z0-9._]{1,64}$`)

// codeOf reduces an error to a short code: AWS's own error code, "Timeout", or "Error". Messages are dropped on purpose.
func codeOf(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) && awsCode.MatchString(ae.ErrorCode()) {
		return ae.ErrorCode()
	}
	var re *azcore.ResponseError // Azure: the error code of the answer, never its message
	if errors.As(err, &re) && awsCode.MatchString(re.ErrorCode) {
		return re.ErrorCode
	}
	if c := gcpCode(err); c != "" { // Google: "quota", the reason word or a word for the HTTP status, never the message
		return c
	}
	if c := ociCode(err); c != "" { // Oracle: the code word of the answer or a word for the HTTP status, never the message
		return c
	}
	var af *azidentity.AuthenticationFailedError
	if errors.As(err, &af) {
		return "AuthenticationFailed"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Timeout"
	}
	return "Error"
}

const probeTimeout = 20 * time.Second

// awsStatus runs one call per group, in order.
func awsStatus(ctx context.Context, api awsAPI, groups []string) cloudStatus {
	st := cloudStatus{Provider: "aws"}
	for _, g := range groups {
		cctx, cancel := context.WithTimeout(ctx, probeTimeout)
		st.Groups = append(st.Groups, cloudGroup{Group: g, Code: codeOrEmpty(api.Probe(cctx, g))})
		cancel()
	}
	return st
}

func codeOrEmpty(err error) string {
	if err == nil {
		return ""
	}
	return codeOf(err)
}

// awsGroups is the list of groups to test: every always-on group, and Cost Explorer and the anomalies only when the customer turned them on.
func awsGroups(costExplorer, anomalies bool) []string {
	var out []string
	for _, r := range perms.AWSReads {
		if !r.Optional || (r.Group == anomalyGroup && anomalies) || (r.Group == "cost-explorer" && costExplorer) {
			out = append(out, r.Group)
		}
	}
	return out
}

// awsGroupsFromEnv is awsGroups for the two switches the chart sets.
func awsGroupsFromEnv() []string {
	return awsGroups(os.Getenv("PHRONTIS_AWS_COST_EXPLORER") == "true", os.Getenv("PHRONTIS_AWS_COST_ANOMALIES") == "true")
}

// awsEnabled: the pod has AWS web identity (IRSA sets the first two) or Pod Identity (sets the third).
func awsEnabled(get func(string) string) bool {
	return (get("AWS_ROLE_ARN") != "" && get("AWS_WEB_IDENTITY_TOKEN_FILE") != "") || get("AWS_CONTAINER_CREDENTIALS_FULL_URI") != ""
}

// awsDaily runs the test once a day (it also runs the Azure checks: one cloud per agent, see newAzureDaily) and holds the answer until one sample has carried it.
type awsDaily struct {
	api        awsAPI
	groups     []string
	now        func() time.Time
	log        io.Writer
	next       time.Time
	label      string      // "AWS", "Azure" or "Google Cloud", for the log
	provider   string      // "azure", "gcp" or "oci"; empty is AWS: the Cloud field says which cloud the groups are from
	idle       idleScanner // S91: nil = no idle checks (no region)
	nextIdle   time.Time
	holdIdle   *idleReport
	advice     adviceScanner // S90: nil = no advice (no region)
	nextAdvice time.Time
	holdAdvice *adviceReport
	anomalies  anomalyScanner // S108: nil = no anomalies (off, or no region)
	nextAnom   time.Time
	holdAnom   *anomalyReport
	armed      bool // set after the first accepted sample: a crash-looping agent with a wrong key must not call AWS (Cost Explorer costs money per call)
	hold       *cloudStatus
}

// take returns the status to attach to the next sample, or nil. A nil receiver (AWS off) gives nil.
func (d *awsDaily) take(ctx context.Context) *cloudStatus {
	if d == nil || !d.armed {
		return nil
	}
	if !d.now().Before(d.next) {
		st := awsStatus(ctx, d.api, slices.DeleteFunc(slices.Clone(d.groups), func(g string) bool { return g == anomalyGroup && d.anomalies != nil })) // the anomalies scan is that group's one read
		if d.provider != "" {
			st.Provider = d.provider
		}
		d.hold, d.next = &st, d.now().Add(24*time.Hour)
		ok := 0
		for _, g := range st.Groups {
			if g.Code == "" {
				ok++
			}
		}
		fmt.Fprintf(d.log, "phrontis agent: %s test: %d of %d reads work\n", cmpLabel(d.label), ok, len(st.Groups))
	}
	return d.hold
}

func cmpLabel(s string) string {
	if s == "" {
		return "AWS"
	}
	return s
}

// takeIdle is take for the S91 idle checks: once a day, after the first accepted sample, and only with a region.
func (d *awsDaily) takeIdle(ctx context.Context, own func() (clusterIDs, error)) *idleReport {
	if d == nil || !d.armed || d.idle == nil {
		return nil
	}
	if !d.now().Before(d.nextIdle) {
		d.holdIdle, d.nextIdle = d.idle.scan(ctx, d.now(), own), d.now().Add(24*time.Hour)
	}
	return d.holdIdle
}

// takeAdvice is takeIdle for the S90 Cost Optimization Hub advice: once a day. own lists this cluster's nodes and volumes, only when a read is due.
func (d *awsDaily) takeAdvice(ctx context.Context, own func() (clusterIDs, error)) *adviceReport {
	if d == nil || !d.armed || d.advice == nil {
		return nil
	}
	if !d.now().Before(d.nextAdvice) {
		d.holdAdvice, d.nextAdvice = d.advice.scan(ctx, own), d.now().Add(24*time.Hour)
	}
	return d.holdAdvice
}

// takeAnomalies is takeAdvice for the S108 AWS cost anomalies: once a day, and only when the customer turned the read on. The scan is the read of
// the group "cost-anomalies", so its code joins today's status (at most 5 AWS calls a day, with no second test call).
func (d *awsDaily) takeAnomalies(ctx context.Context) *anomalyReport {
	if d == nil || !d.armed || d.anomalies == nil {
		return nil
	}
	if !d.now().Before(d.nextAnom) {
		var code string
		d.holdAnom, code = d.anomalies.scan(ctx, d.now())
		d.nextAnom = d.now().Add(24 * time.Hour)
		d.setCode(anomalyGroup, code)
	}
	return d.holdAnom
}

// setCode sets the code of one group of today's status, if it has not been sent yet (the advice read learns the quota ran out after the test).
func (d *awsDaily) setCode(group, code string) {
	if d != nil && d.hold != nil {
		for i := range d.hold.Groups {
			if d.hold.Groups[i].Group == group {
				d.hold.Groups[i].Code = code
				return
			}
		}
		if group == anomalyGroup { // not tested by the daily test: its scan adds it
			d.hold.Groups = append(d.hold.Groups, cloudGroup{Group: group, Code: code})
		}
	}
}

// shipped is called after each attempt to post. shortcut: the status is sent once; if that post fails it waits for
// tomorrow's test (the server marks it stale only after 48 h). The alternative, retrying every tick, would make an
// API that does not know the field drop every sample.
func (d *awsDaily) shipped(ok bool) {
	if d != nil {
		d.armed = d.armed || ok
		d.hold, d.holdIdle, d.holdAdvice, d.holdAnom = nil, nil, nil, nil
	}
}

// newAWSDaily is nil when the pod has no AWS identity.
func newAWSDaily(ctx context.Context, log io.Writer) *awsDaily {
	if !awsEnabled(os.Getenv) {
		return nil
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: AWS is off:", codeOf(err))
		return nil
	}
	if cfg.Region == "" { // Pod Identity sets no AWS_REGION: say so once, not "Error" for every read
		return &awsDaily{api: noRegion{}, groups: awsGroupsFromEnv(), now: time.Now, log: log}
	}
	d := &awsDaily{api: newSDKProbe(cfg), groups: awsGroupsFromEnv(), now: time.Now, log: log,
		idle:   idleChecks{api: newSDKIdle(cfg), region: cfg.Region, log: log},
		advice: hubChecks{api: sdkHub{hub: costoptimizationhub.NewFromConfig(cfg, func(o *costoptimizationhub.Options) { o.Region = globalRegion }), sts: sts.NewFromConfig(cfg)}, log: log}}
	if slices.Contains(d.groups, anomalyGroup) {
		d.anomalies = anomalyChecks{api: sdkAnomalies{ce: costexplorer.NewFromConfig(cfg, func(o *costexplorer.Options) { o.Region = globalRegion }), sts: sts.NewFromConfig(cfg)}, log: log}
	}
	return d
}

// noRegion answers every read with one code, so the Settings page shows the cause.
type noRegion struct{}

func (noRegion) Probe(context.Context, string) error {
	return &smithy.GenericAPIError{Code: "NoRegion"}
}

type sdkProbe struct {
	ec2 *ec2.Client
	rds *rds.Client
	elb *elasticloadbalancingv2.Client
	cw  *cloudwatch.Client
	hub *costoptimizationhub.Client
	opt *computeoptimizer.Client
	ce  *costexplorer.Client
	now func() time.Time
}

const globalRegion = "us-east-1" // Cost Optimization Hub and Cost Explorer answer only here

func newSDKProbe(cfg aws.Config) *sdkProbe {
	return &sdkProbe{
		ec2: ec2.NewFromConfig(cfg), rds: rds.NewFromConfig(cfg), elb: elasticloadbalancingv2.NewFromConfig(cfg),
		cw: cloudwatch.NewFromConfig(cfg), opt: computeoptimizer.NewFromConfig(cfg), now: time.Now,
		hub: costoptimizationhub.NewFromConfig(cfg, func(o *costoptimizationhub.Options) { o.Region = globalRegion }),
		ce:  costexplorer.NewFromConfig(cfg, func(o *costexplorer.Options) { o.Region = globalRegion }),
	}
}

// Probe is one cheap read per group: the smallest page, and only our own snapshots and images.
func (p *sdkProbe) Probe(ctx context.Context, group string) (err error) {
	switch group {
	case "ec2-instances":
		_, err = p.ec2.DescribeInstances(ctx, &ec2.DescribeInstancesInput{MaxResults: aws.Int32(5)})
	case "ec2-volumes":
		_, err = p.ec2.DescribeVolumes(ctx, &ec2.DescribeVolumesInput{MaxResults: aws.Int32(5)})
	case "ec2-snapshots":
		_, err = p.ec2.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{OwnerIds: []string{"self"}, MaxResults: aws.Int32(5)})
	case "ec2-addresses":
		_, err = p.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	case "ec2-nat-gateways":
		_, err = p.ec2.DescribeNatGateways(ctx, &ec2.DescribeNatGatewaysInput{MaxResults: aws.Int32(5)})
	case "ec2-images":
		_, err = p.ec2.DescribeImages(ctx, &ec2.DescribeImagesInput{Owners: []string{"self"}, MaxResults: aws.Int32(5)})
	case "rds":
		_, err = p.rds.DescribeDBInstances(ctx, &rds.DescribeDBInstancesInput{MaxRecords: aws.Int32(20)})
	case "elbv2":
		_, err = p.elb.DescribeLoadBalancers(ctx, &elasticloadbalancingv2.DescribeLoadBalancersInput{PageSize: aws.Int32(1)})
	case "cloudwatch":
		end := p.now().UTC().Truncate(time.Minute)
		_, err = p.cw.GetMetricData(ctx, &cloudwatch.GetMetricDataInput{StartTime: aws.Time(end.Add(-time.Hour)), EndTime: aws.Time(end),
			MetricDataQueries: []cwtypes.MetricDataQuery{{Id: aws.String("q"), MetricStat: &cwtypes.MetricStat{
				Metric: &cwtypes.Metric{Namespace: aws.String("AWS/EC2"), MetricName: aws.String("CPUUtilization")}, Period: aws.Int32(3600), Stat: aws.String("Average")}}}})
	case "cost-optimization-hub":
		_, err = p.hub.ListRecommendations(ctx, &costoptimizationhub.ListRecommendationsInput{MaxResults: aws.Int32(1)})
	case "compute-optimizer":
		_, err = p.opt.GetRecommendationSummaries(ctx, &computeoptimizer.GetRecommendationSummariesInput{MaxResults: aws.Int32(1)})
	case anomalyGroup: // one request; the daily test leaves it to the scan (see awsDaily.take)
		day := p.now().UTC().Truncate(24 * time.Hour)
		_, err = p.ce.GetAnomalies(ctx, &costexplorer.GetAnomaliesInput{MaxResults: aws.Int32(1), DateInterval: &cetypes.AnomalyDateInterval{
			StartDate: aws.String(day.AddDate(0, 0, -1).Format("2006-01-02")), EndDate: aws.String(day.Format("2006-01-02"))}})
	case "cost-explorer":
		day := p.now().UTC().Truncate(24 * time.Hour)
		_, err = p.ce.GetCostAndUsage(ctx, &costexplorer.GetCostAndUsageInput{Granularity: cetypes.GranularityDaily, Metrics: []string{"UnblendedCost"},
			TimePeriod: &cetypes.DateInterval{Start: aws.String(day.AddDate(0, 0, -1).Format("2006-01-02")), End: aws.String(day.Format("2006-01-02"))}})
	default:
		err = errors.New("unknown group")
	}
	return err
}
