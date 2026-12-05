package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
)

var idleNow = time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)

func daysAgo(d int) *time.Time { t := idleNow.Add(-time.Duration(d) * 24 * time.Hour); return &t }

// fakeIdle is the AWS account: what each read returns, and which reads fail.
type fakeIdle struct {
	acct      string
	addrs     []ec2types.Address
	snaps     []ec2types.Snapshot
	images    []ec2types.Image
	nats      []ec2types.NatGateway
	natBytes  map[string]float64
	lbs       []elbtypes.LoadBalancer
	tgs       map[string][]string // lb ARN -> target groups
	healthy   map[string]int      // target group ARN -> healthy targets
	fail      map[string]error
	natWindow [2]time.Time
}

func (f *fakeIdle) Account(context.Context) (string, error) { return f.acct, f.fail["account"] }
func (f *fakeIdle) Addresses(context.Context) ([]ec2types.Address, error) {
	return f.addrs, f.fail["addresses"]
}
func (f *fakeIdle) Snapshots(context.Context) ([]ec2types.Snapshot, error) {
	return f.snaps, f.fail["snapshots"]
}
func (f *fakeIdle) Images(context.Context) ([]ec2types.Image, error) {
	return f.images, f.fail["images"]
}
func (f *fakeIdle) NATs(context.Context) ([]ec2types.NatGateway, error) {
	return f.nats, f.fail["nats"]
}
func (f *fakeIdle) NATBytes(_ context.Context, ids []string, start, end time.Time) (map[string]float64, error) {
	f.natWindow = [2]time.Time{start, end}
	out := map[string]float64{}
	for _, id := range ids {
		if v, ok := f.natBytes[id]; ok {
			out[id] = v
		}
	}
	return out, f.fail["natbytes"]
}
func (f *fakeIdle) LBs(context.Context) ([]elbtypes.LoadBalancer, error) { return f.lbs, f.fail["lbs"] }
func (f *fakeIdle) TargetGroups(_ context.Context, arn string) ([]string, error) {
	return f.tgs[arn], f.fail["tg:"+arn]
}
func (f *fakeIdle) HealthyTargets(_ context.Context, tg string) (int, error) {
	return f.healthy[tg], f.fail["health:"+tg]
}

const lbPre = "arn:aws:elasticloadbalancing:eu-central-1:123456789012:loadbalancer/"

func lb(kind, name string, ageDays int) elbtypes.LoadBalancer {
	t := elbtypes.LoadBalancerTypeEnumApplication
	if kind == "net" {
		t = elbtypes.LoadBalancerTypeEnumNetwork
	}
	return elbtypes.LoadBalancer{LoadBalancerArn: aws.String(lbPre + kind + "/" + name + "/0123456789abcdef"), Type: t, CreatedTime: daysAgo(ageDays),
		State: &elbtypes.LoadBalancerState{Code: elbtypes.LoadBalancerStateEnumActive}}
}

func mkSnap(id string, gib int32, ageDays int) ec2types.Snapshot {
	return ec2types.Snapshot{SnapshotId: aws.String(id), VolumeSize: aws.Int32(gib), StartTime: daysAgo(ageDays), State: ec2types.SnapshotStateCompleted,
		Description: aws.String("secret description"), Tags: []ec2types.Tag{{Key: aws.String("Name"), Value: aws.String("secret name")}}}
}

func scanOf(t *testing.T, f *fakeIdle) (*idleReport, string) {
	t.Helper()
	if f.acct == "" {
		f.acct = "123456789012"
	}
	var log strings.Builder
	return idleChecks{api: f, region: "eu-central-1", log: &log}.scan(context.Background(), idleNow, nil), log.String()
}

func idsOf(r *idleReport, kind string) []string {
	var ids []string
	for _, f := range r.Findings {
		if f.Kind == kind {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

func TestIdleEIP(t *testing.T) {
	r, _ := scanOf(t, &fakeIdle{addrs: []ec2types.Address{
		{AllocationId: aws.String("eipalloc-0a1")},                                          // no association: idle
		{AllocationId: aws.String("eipalloc-0b2"), AssociationId: aws.String("eipassoc-1")}, // in use
		{PublicIp: aws.String("203.0.113.9")},                                               // no allocation id (EC2-Classic): skipped
	}})
	if got := idsOf(r, "eip"); !slices.Equal(got, []string{"eipalloc-0a1"}) || !slices.Contains(r.Kinds, "eip") {
		t.Errorf("eip findings %v kinds %v", got, r.Kinds)
	}
}

func TestIdleSnapshots(t *testing.T) {
	f := &fakeIdle{
		snaps: []ec2types.Snapshot{mkSnap("snap-0a1", 100, 91), mkSnap("snap-0b2", 50, 89), mkSnap("snap-0c3", 20, 400), mkSnap("snap-0d4", 10, 90)},
		images: []ec2types.Image{{BlockDeviceMappings: []ec2types.BlockDeviceMapping{
			{Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String("snap-0c3")}}, {DeviceName: aws.String("/dev/sdb")}}}},
	}
	f.snaps = append(f.snaps, ec2types.Snapshot{SnapshotId: aws.String("snap-0e5"), VolumeSize: aws.Int32(5), StartTime: daysAgo(200), State: ec2types.SnapshotStateCompleted, StorageTier: ec2types.StorageTierArchive})
	f.snaps = append(f.snaps, ec2types.Snapshot{SnapshotId: aws.String("snap-0f6"), VolumeSize: aws.Int32(5), StartTime: daysAgo(200), State: ec2types.SnapshotStatePending})
	r, _ := scanOf(t, f)
	// 91 days: flagged. 89 days, exactly 90 days, an AMI's snapshot, an archived one and an unfinished one: not.
	if got := idsOf(r, "snapshot"); !slices.Equal(got, []string{"snap-0a1"}) {
		t.Fatalf("snapshots %v", got)
	}
	if x := r.Findings[0]; x.GiB != 100 || x.AgeDays != 91 {
		t.Errorf("size and age %+v", x)
	}
	// Only what the story allows leaves: no description, tag or name.
	b, _ := json.Marshal(r)
	for _, bad := range []string{"secret", "Description", "Tags", "Name"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("the report carries %q: %s", bad, b)
		}
	}
}

// If the AMIs cannot be read, a snapshot may belong to one: nothing is flagged and the kind is not "whole".
func TestIdleSnapshotsNeedImages(t *testing.T) {
	r, log := scanOf(t, &fakeIdle{snaps: []ec2types.Snapshot{mkSnap("snap-0a1", 1, 300)}, fail: map[string]error{"images": errors.New("arn:aws:iam::123456789012:role/x not authorized")}})
	if len(idsOf(r, "snapshot")) != 0 || slices.Contains(r.Kinds, "snapshot") {
		t.Errorf("flagged without the AMI list: %+v", r)
	}
	if strings.Contains(log, "123456789012") || strings.Contains(log, "not authorized") {
		t.Errorf("the log has a message: %q", log)
	}
}

func TestIdleLoadBalancers(t *testing.T) {
	idle, busy, mixed, noTG, fresh, k8s := lb("app", "idle", 30), lb("net", "busy", 30), lb("app", "mixed", 30), lb("net", "none", 30), lb("app", "new", 2), lb("app", "k8s-ns-svc-abc123", 30)
	gw := lb("app", "gw", 30)
	gw.Type = elbtypes.LoadBalancerTypeEnumGateway
	inactive := lb("app", "prov", 30)
	inactive.State.Code = elbtypes.LoadBalancerStateEnumProvisioning
	arn := func(l elbtypes.LoadBalancer) string { return aws.ToString(l.LoadBalancerArn) }
	f := &fakeIdle{
		lbs: []elbtypes.LoadBalancer{idle, busy, mixed, noTG, fresh, k8s, gw, inactive},
		tgs: map[string][]string{arn(idle): {"tg1", "tg2"}, arn(busy): {"tg3"}, arn(mixed): {"tg4", "tg5"}, arn(fresh): {"tg6"}, arn(k8s): {"tg7"}},
		// idle: two groups, no healthy target. busy: one healthy. mixed: one group empty, one healthy.
		healthy: map[string]int{"tg1": 0, "tg2": 0, "tg3": 2, "tg4": 0, "tg5": 1},
	}
	r, _ := scanOf(t, f)
	got := idsOf(r, "lb")
	slices.Sort(got)
	want := []string{arn(idle), arn(noTG)} // no target group at all counts as idle
	slices.Sort(want)
	if !slices.Equal(got, want) || !slices.Contains(r.Kinds, "lb") {
		t.Fatalf("lb findings %v, want %v (kinds %v)", got, want, r.Kinds)
	}
}

func TestIdleLoadBalancerErrorIsUnknown(t *testing.T) {
	l := lb("app", "x", 30)
	f := &fakeIdle{lbs: []elbtypes.LoadBalancer{l}, tgs: map[string][]string{aws.ToString(l.LoadBalancerArn): {"tg1"}}, fail: map[string]error{"health:tg1": errors.New("x")}}
	r, _ := scanOf(t, f)
	if len(idsOf(r, "lb")) != 0 || slices.Contains(r.Kinds, "lb") {
		t.Errorf("a failed health read flagged or finished the kind: %+v", r)
	}
}

func TestIdleNAT(t *testing.T) {
	nat := func(id string, ageDays int, st ec2types.NatGatewayState) ec2types.NatGateway {
		return ec2types.NatGateway{NatGatewayId: aws.String(id), CreateTime: daysAgo(ageDays), State: st}
	}
	f := &fakeIdle{
		nats: []ec2types.NatGateway{nat("nat-0a1", 40, "available"), nat("nat-0b2", 40, "available"), nat("nat-0c3", 5, "available"), nat("nat-0d4", 40, "deleted"), nat("nat-0e5", 40, "available")},
		// a1 carried nothing; b2 carried 1 byte; c3 is too young; d4 is deleted; e5 has no complete answer
		natBytes: map[string]float64{"nat-0a1": 0, "nat-0b2": 1},
	}
	r, _ := scanOf(t, f)
	if got := idsOf(r, "nat"); !slices.Equal(got, []string{"nat-0a1"}) {
		t.Fatalf("nat findings %v", got)
	}
	if slices.Contains(r.Kinds, "nat") {
		t.Error("a gateway without an answer still marks the kind whole")
	}
	if d := f.natWindow[1].Sub(f.natWindow[0]); d != 14*24*time.Hour {
		t.Errorf("window %v, want 14 days", d)
	}
	if r.Findings[0].AgeDays != 40 {
		t.Errorf("age %d", r.Findings[0].AgeDays)
	}
}

func TestIdleCapAndAccount(t *testing.T) {
	var addrs []ec2types.Address
	for i := 0; i < 600; i++ {
		addrs = append(addrs, ec2types.Address{AllocationId: aws.String(fmt.Sprintf("eipalloc-%08x", i))})
	}
	r, _ := scanOf(t, &fakeIdle{addrs: addrs})
	if len(r.Findings) != 500 || slices.Contains(r.Kinds, "eip") {
		t.Errorf("%d findings, kinds %v: want 500 and the cut kind not whole", len(r.Findings), r.Kinds)
	}
	if r.Account != "123456789012" || r.Region != "eu-central-1" {
		t.Errorf("account %q region %q", r.Account, r.Region)
	}
	var log strings.Builder
	if (idleChecks{api: &fakeIdle{fail: map[string]error{"account": errors.New("x")}}, region: "r", log: &log}).scan(context.Background(), idleNow, nil) != nil {
		t.Error("no account must give no report")
	}
}

// Everything that fails or is empty still reports the account, so the server can forget what AWS no longer lists.
func TestIdleEmptyAccountStillReports(t *testing.T) {
	r, _ := scanOf(t, &fakeIdle{})
	if r == nil || len(r.Findings) != 0 || !slices.Equal(r.Kinds, []string{"eip", "snapshot", "lb", "nat"}) {
		t.Errorf("%+v", r)
	}
}

type fakeScanner struct{ calls int }

func (f *fakeScanner) scan(context.Context, time.Time, func() (clusterIDs, error)) *idleReport {
	f.calls++
	return &idleReport{Account: "123456789012", Region: "eu-central-1", Kinds: []string{"eip"}}
}

func TestIdleDailyAndSampleField(t *testing.T) {
	now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	sc := &fakeScanner{}
	d := &awsDaily{api: &fakeAWS{}, groups: []string{"rds"}, now: func() time.Time { return now }, log: io.Discard, idle: sc}
	if d.takeIdle(context.Background(), nil) != nil || sc.calls != 0 {
		t.Fatal("scanned before the first accepted sample")
	}
	d.shipped(true)
	if d.takeIdle(context.Background(), nil) == nil || sc.calls != 1 {
		t.Fatal("no scan after the first accepted sample")
	}
	d.shipped(true)
	now = now.Add(23 * time.Hour)
	if d.takeIdle(context.Background(), nil) != nil || sc.calls != 1 {
		t.Fatal("scanned twice in a day")
	}
	now = now.Add(time.Hour)
	if d.takeIdle(context.Background(), nil) == nil || sc.calls != 2 {
		t.Fatal("no scan after a day")
	}
	var off *awsDaily
	if off.takeIdle(context.Background(), nil) != nil {
		t.Fatal("AWS off must give nothing")
	}
	if (&awsDaily{armed: true}).takeIdle(context.Background(), nil) != nil { // no region: no scanner
		t.Fatal("no scanner must give nothing")
	}
	if b, _ := json.Marshal(sample{}); strings.Contains(string(b), "Idle") {
		t.Errorf("an empty Idle is sent: %s", b)
	}
}

// The real request, against a local server that refuses it: it names only the NAT gateway namespace and the ids asked about.
func TestSDKIdleNATQuery(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	s := newSDKIdle(aws.Config{Region: "eu-central-1", BaseEndpoint: aws.String(srv.URL), RetryMaxAttempts: 1,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}, nil
		})})
	if _, err := s.NATBytes(context.Background(), []string{"nat-0a1", "nat-0b2"}, idleNow.Add(-14*24*time.Hour), idleNow); err == nil {
		t.Fatal("a refused call gave no error")
	}
	for _, want := range []string{"AWS/NATGateway", "BytesOutToDestination", "nat-0a1", "nat-0b2", "FILL(m0, 0)"} {
		if !strings.Contains(body, want) {
			t.Errorf("request lacks %q: %q", want, body)
		}
	}
	for _, bad := range []string{"AWS/EC2", "AWS/S3", "AWS/RDS"} {
		if strings.Contains(body, bad) {
			t.Errorf("request names %q", bad)
		}
	}
}

// A gateway has a sum only when every page of its answer is Complete; a partial page is no answer, never a zero.
func TestAddNATResults(t *testing.T) {
	batch := []string{"nat-0a1", "nat-0b2", "nat-0c3"}
	sums, done := map[string]float64{}, map[string]bool{}
	addNATResults(batch, []cwtypes.MetricDataResult{
		{Id: aws.String("f0"), StatusCode: cwtypes.StatusCodeComplete, Values: []float64{0, 0}},
		{Id: aws.String("f1"), StatusCode: cwtypes.StatusCodePartialData, Values: []float64{0}},
		{Id: aws.String("f2"), StatusCode: cwtypes.StatusCodeComplete, Values: []float64{5}},
		{Id: aws.String("f9"), StatusCode: cwtypes.StatusCodeComplete, Values: []float64{5}}, // not in the batch
		{Id: aws.String("x"), StatusCode: cwtypes.StatusCodeComplete},
	}, sums, done)
	addNATResults(batch, []cwtypes.MetricDataResult{{Id: aws.String("f0"), StatusCode: cwtypes.StatusCodePartialData}}, sums, done) // a later page
	if !done["nat-0c3"] || sums["nat-0c3"] != 5 || done["nat-0b2"] || done["nat-0a1"] || len(sums) != 3 {
		t.Errorf("sums %v done %v", sums, done)
	}
}
