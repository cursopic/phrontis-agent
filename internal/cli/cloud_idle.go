package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// The agent's own idle checks, once a day, in its own region. It sends the kind, the resource id, a size
// or an age and the region. Never a description, a tag or a name (a load balancer's ARN is its id and holds its name).
// The reads are only the ones in perms.AWSReads, and CloudWatch is asked only for AWS/NATGateway. Nothing is deleted.

// Thresholds of the checks.
const (
	idleSnapshotDays = 90 // an owned snapshot older than this that no owned AMI uses
	idleNATDays      = 14 // a NAT gateway with no bytes out for this long
	idleLBMinDays    = 7  // a load balancer younger than this may still be set up
	idleMax          = 500
	idleMaxLBs       = 200 // load balancers read per day: each needs a call per target group
	idleScanTime     = 3 * time.Minute
)

// idleFinding must match store.IdleFinding. A load balancer's ID is its ARN, which also says whether it is application or network.
type idleFinding struct {
	Kind    string // eip, snapshot, lb, nat; Azure: disk, pip
	ID      string
	GiB     int    `json:",omitempty"`
	AgeDays int    `json:",omitempty"`
	Region  string `json:",omitempty"` // Azure only: a subscription spans regions
	Sku     string `json:",omitempty"` // Azure only: the disk type or the public IP tier, to price it
	IPs     int    `json:",omitempty"` // Google Cloud NAT only: external IPs set by hand (0 = not known)
}

// idleReport is the Idle field of a sample; it must match store.IdleReport. Kinds are those read in full: the server
// forgets stored findings of a kind that are no longer listed, so a kind that failed or was cut short is left out.
type idleReport struct {
	Cloud    string `json:",omitempty"` // "azure" or "gcp"; empty is AWS
	Account  string
	Region   string
	Kinds    []string
	Findings []idleFinding
}

// idleAPI is the seam for tests: the reads the checks need, with the SDK's own types.
type idleAPI interface {
	Account(ctx context.Context) (string, error)
	Addresses(ctx context.Context) ([]ec2types.Address, error)
	Snapshots(ctx context.Context) ([]ec2types.Snapshot, error) // owner self
	Images(ctx context.Context) ([]ec2types.Image, error)       // owner self
	NATs(ctx context.Context) ([]ec2types.NatGateway, error)
	// NATBytes is the sum of BytesOutToDestination over [start, end) for each NAT gateway whose answer is complete; a missing id has no answer.
	NATBytes(ctx context.Context, ids []string, start, end time.Time) (map[string]float64, error)
	LBs(ctx context.Context) ([]elbtypes.LoadBalancer, error)
	TargetGroups(ctx context.Context, lbARN string) ([]string, error)
	HealthyTargets(ctx context.Context, tgARN string) (int, error)
}

// idleScanner is what awsDaily asks once a day; nil means no idle checks.
type idleScanner interface {
	scan(ctx context.Context, now time.Time, own func() (clusterIDs, error)) *idleReport
}

type idleChecks struct {
	api    idleAPI
	region string
	log    io.Writer
}

func (c idleChecks) scan(ctx context.Context, now time.Time, _ func() (clusterIDs, error)) *idleReport {
	ctx, cancel := context.WithTimeout(ctx, idleScanTime)
	defer cancel()
	acct, err := c.api.Account(ctx)
	if err != nil || acct == "" {
		fmt.Fprintln(c.log, "phrontis agent: AWS idle checks: no account:", codeOf(err))
		return nil
	}
	rep := &idleReport{Account: acct, Region: c.region}
	for _, k := range []struct {
		kind string
		run  func(context.Context, time.Time) ([]idleFinding, bool, error)
	}{{"eip", c.eips}, {"snapshot", c.snapshots}, {"lb", c.lbs}, {"nat", c.nats}} {
		fs, whole, err := k.run(ctx, now)
		if err != nil {
			fmt.Fprintf(c.log, "phrontis agent: AWS idle check %s: %s\n", k.kind, codeOf(err)) // the code only: no message, ARN or id
			continue
		}
		if room := idleMax - len(rep.Findings); len(fs) > room {
			fs, whole = fs[:room], false
		}
		rep.Findings = append(rep.Findings, fs...)
		if whole {
			rep.Kinds = append(rep.Kinds, k.kind)
		}
	}
	fmt.Fprintf(c.log, "phrontis agent: AWS idle checks: %d findings\n", len(rep.Findings))
	return rep
}

func days(now, then time.Time) int { return int(now.Sub(then) / (24 * time.Hour)) }

// eips: an Elastic IP with an allocation and no association.
func (c idleChecks) eips(ctx context.Context, _ time.Time) ([]idleFinding, bool, error) {
	as, err := c.api.Addresses(ctx)
	var out []idleFinding
	for _, a := range as {
		if aws.ToString(a.AllocationId) != "" && aws.ToString(a.AssociationId) == "" {
			out = append(out, idleFinding{Kind: "eip", ID: aws.ToString(a.AllocationId)})
		}
	}
	return out, true, err
}

// snapshots: owned, finished, standard tier, older than 90 days, and in no owned AMI. If the AMIs cannot be read, nothing is flagged.
func (c idleChecks) snapshots(ctx context.Context, now time.Time) ([]idleFinding, bool, error) {
	imgs, err := c.api.Images(ctx)
	if err != nil {
		return nil, false, err
	}
	used := map[string]bool{}
	for _, im := range imgs {
		for _, m := range im.BlockDeviceMappings {
			if m.Ebs != nil {
				used[aws.ToString(m.Ebs.SnapshotId)] = true
			}
		}
	}
	ss, err := c.api.Snapshots(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []idleFinding
	for _, s := range ss {
		id := aws.ToString(s.SnapshotId)
		if id == "" || used[id] || s.State != ec2types.SnapshotStateCompleted || s.StorageTier == ec2types.StorageTierArchive ||
			s.StartTime == nil || now.Sub(*s.StartTime) <= idleSnapshotDays*24*time.Hour {
			continue
		}
		out = append(out, idleFinding{Kind: "snapshot", ID: id, GiB: int(aws.ToInt32(s.VolumeSize)), AgeDays: days(now, *s.StartTime)})
	}
	return out, true, nil
}

// k8sLB is a name that a cluster's own controller gives: the AWS Load Balancer Controller ("k8s-...") or the in-tree one ("a" and 31 hex).
// Those belong to a Kubernetes Service and the load balancer check already reports them when idle, so they are left out here and nothing counts twice.
var k8sLB = regexp.MustCompile(`^(k8s-|a[0-9a-f]{31}$)`)

// lbs: an active Application or Network load balancer, older than a week, with no healthy target in any target group (or no target group).
// Classic load balancers are skipped: the role has no read for them.
func (c idleChecks) lbs(ctx context.Context, now time.Time) ([]idleFinding, bool, error) {
	all, err := c.api.LBs(ctx)
	if err != nil {
		return nil, false, err
	}
	var out []idleFinding
	whole := true
	checked := 0
	for _, lb := range all {
		arn := aws.ToString(lb.LoadBalancerArn)
		parts := strings.Split(arn, "/")
		if (lb.Type != elbtypes.LoadBalancerTypeEnumApplication && lb.Type != elbtypes.LoadBalancerTypeEnumNetwork) || lb.State == nil || lb.State.Code != elbtypes.LoadBalancerStateEnumActive ||
			lb.CreatedTime == nil || now.Sub(*lb.CreatedTime) < idleLBMinDays*24*time.Hour || len(parts) < 3 || k8sLB.MatchString(parts[2]) {
			continue
		}
		if checked++; checked > idleMaxLBs {
			whole = false
			break
		}
		idle := true
		tgs, err := c.api.TargetGroups(ctx, arn)
		for i := 0; err == nil && i < len(tgs) && idle; i++ {
			var n int
			if n, err = c.api.HealthyTargets(ctx, tgs[i]); n > 0 {
				idle = false
			}
		}
		if err != nil {
			whole = false // not idle, not busy: unknown
		} else if idle {
			out = append(out, idleFinding{Kind: "lb", ID: arn})
		}
	}
	return out, whole, nil
}

// nats: an available NAT gateway older than 14 days that carried 0 bytes out in those 14 days.
// shortcut: a gateway with no datapoint at all counts as 0 bytes (CloudWatch may publish nothing when idle); a failed read counts as nothing.
func (c idleChecks) nats(ctx context.Context, now time.Time) ([]idleFinding, bool, error) {
	ns, err := c.api.NATs(ctx)
	if err != nil {
		return nil, false, err
	}
	var ids []string
	age := map[string]int{}
	for _, n := range ns {
		id := aws.ToString(n.NatGatewayId)
		if id != "" && n.State == ec2types.NatGatewayStateAvailable && n.CreateTime != nil && now.Sub(*n.CreateTime) >= idleNATDays*24*time.Hour {
			ids = append(ids, id)
			age[id] = days(now, *n.CreateTime)
		}
	}
	if len(ids) == 0 {
		return nil, true, nil
	}
	sums, err := c.api.NATBytes(ctx, ids, now.Add(-idleNATDays*24*time.Hour), now)
	if err != nil {
		return nil, false, err
	}
	var out []idleFinding
	whole := true
	for _, id := range ids {
		s, ok := sums[id]
		if !ok {
			whole = false // the answer was partial: do not say the gateway is busy or idle
		} else if s == 0 {
			out = append(out, idleFinding{Kind: "nat", ID: id, AgeDays: age[id]})
		}
	}
	return out, whole, nil
}

// sdkIdle reads AWS with the SDK: only Describe calls and GetMetricData for AWS/NATGateway.
type sdkIdle struct {
	ec2 *ec2.Client
	elb *elasticloadbalancingv2.Client
	cw  *cloudwatch.Client
	sts *sts.Client
}

func newSDKIdle(cfg aws.Config) sdkIdle {
	return sdkIdle{ec2: ec2.NewFromConfig(cfg), elb: elasticloadbalancingv2.NewFromConfig(cfg), cw: cloudwatch.NewFromConfig(cfg), sts: sts.NewFromConfig(cfg)}
}

func (s sdkIdle) Account(ctx context.Context) (string, error) {
	out, err := s.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}) // needs no IAM right
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Account), nil
}

func (s sdkIdle) Addresses(ctx context.Context) ([]ec2types.Address, error) {
	out, err := s.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	if err != nil {
		return nil, err
	}
	return out.Addresses, nil
}

func (s sdkIdle) Snapshots(ctx context.Context) (all []ec2types.Snapshot, err error) {
	p := ec2.NewDescribeSnapshotsPaginator(s.ec2, &ec2.DescribeSnapshotsInput{OwnerIds: []string{"self"}})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, out.Snapshots...)
	}
	return all, nil
}

func (s sdkIdle) Images(ctx context.Context) (all []ec2types.Image, err error) {
	p := ec2.NewDescribeImagesPaginator(s.ec2, &ec2.DescribeImagesInput{Owners: []string{"self"}})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, out.Images...)
	}
	return all, nil
}

func (s sdkIdle) NATs(ctx context.Context) (all []ec2types.NatGateway, err error) {
	p := ec2.NewDescribeNatGatewaysPaginator(s.ec2, &ec2.DescribeNatGatewaysInput{})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, out.NatGateways...)
	}
	return all, nil
}

// NATBytes asks for the daily sums of BytesOutToDestination, 100 gateways a call. FILL(m, 0) turns a missing day into 0.
func (s sdkIdle) NATBytes(ctx context.Context, ids []string, start, end time.Time) (map[string]float64, error) {
	got := map[string]float64{}
	for batch := range slices.Chunk(ids, 100) {
		var qs []cwtypes.MetricDataQuery
		for i, id := range batch {
			qs = append(qs,
				cwtypes.MetricDataQuery{Id: aws.String(fmt.Sprintf("m%d", i)), ReturnData: aws.Bool(false), MetricStat: &cwtypes.MetricStat{
					Metric: &cwtypes.Metric{Namespace: aws.String("AWS/NATGateway"), MetricName: aws.String("BytesOutToDestination"),
						Dimensions: []cwtypes.Dimension{{Name: aws.String("NatGatewayId"), Value: aws.String(id)}}},
					Period: aws.Int32(86400), Stat: aws.String("Sum")}},
				cwtypes.MetricDataQuery{Id: aws.String(fmt.Sprintf("f%d", i)), Expression: aws.String(fmt.Sprintf("FILL(m%d, 0)", i)), ReturnData: aws.Bool(true)})
		}
		in := &cloudwatch.GetMetricDataInput{StartTime: aws.Time(start.UTC().Truncate(time.Minute)), EndTime: aws.Time(end.UTC().Truncate(time.Minute)), MetricDataQueries: qs}
		sums, complete := map[string]float64{}, map[string]bool{}
		for {
			out, err := s.cw.GetMetricData(ctx, in)
			if err != nil {
				return nil, err
			}
			addNATResults(batch, out.MetricDataResults, sums, complete)
			if out.NextToken == nil {
				break
			}
			in.NextToken = out.NextToken
		}
		for id, ok := range complete {
			if ok {
				got[id] = sums[id]
			}
		}
	}
	return got, nil
}

// addNATResults adds the daily values of each "f<i>" result to the sum of batch[i]. A gateway has an answer only if every page of it is Complete.
func addNATResults(batch []string, rs []cwtypes.MetricDataResult, sums map[string]float64, complete map[string]bool) {
	for _, r := range rs {
		var i int
		if _, err := fmt.Sscanf(aws.ToString(r.Id), "f%d", &i); err != nil || i < 0 || i >= len(batch) {
			continue
		}
		for _, v := range r.Values {
			sums[batch[i]] += v
		}
		if done, seen := complete[batch[i]]; !seen || done {
			complete[batch[i]] = r.StatusCode == cwtypes.StatusCodeComplete
		}
	}
}

func (s sdkIdle) LBs(ctx context.Context) (all []elbtypes.LoadBalancer, err error) {
	p := elasticloadbalancingv2.NewDescribeLoadBalancersPaginator(s.elb, &elasticloadbalancingv2.DescribeLoadBalancersInput{})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, out.LoadBalancers...)
	}
	return all, nil
}

func (s sdkIdle) TargetGroups(ctx context.Context, lbARN string) (arns []string, err error) {
	p := elasticloadbalancingv2.NewDescribeTargetGroupsPaginator(s.elb, &elasticloadbalancingv2.DescribeTargetGroupsInput{LoadBalancerArn: aws.String(lbARN)})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, g := range out.TargetGroups {
			arns = append(arns, aws.ToString(g.TargetGroupArn))
		}
	}
	return arns, nil
}

func (s sdkIdle) HealthyTargets(ctx context.Context, tgARN string) (n int, err error) {
	out, err := s.elb.DescribeTargetHealth(ctx, &elasticloadbalancingv2.DescribeTargetHealthInput{TargetGroupArn: aws.String(tgARN)})
	if err != nil {
		return 0, err
	}
	for _, d := range out.TargetHealthDescriptions {
		if d.TargetHealth != nil && d.TargetHealth.State == elbtypes.TargetHealthStateEnumHealthy {
			n++
		}
	}
	return n, nil
}
