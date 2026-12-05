package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	hubtypes "github.com/aws/aws-sdk-go-v2/service/costoptimizationhub/types"
	"github.com/aws/smithy-go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeHub struct {
	recs  []hubtypes.Recommendation
	whole bool
	err   error
}

func (f fakeHub) Account(context.Context) (string, error) { return "123456789012", nil }
func (f fakeHub) Recs(context.Context, string) ([]hubtypes.Recommendation, bool, error) {
	return f.recs, f.whole, f.err
}

func rec(act, typ, id string, saving float64) hubtypes.Recommendation {
	return hubtypes.Recommendation{ActionType: aws.String(act), CurrentResourceType: aws.String(typ), ResourceId: aws.String(id), Region: aws.String("eu-central-1"),
		CurrencyCode: aws.String("USD"), EstimatedMonthlySavings: aws.Float64(saving), CurrentResourceSummary: aws.String("m5.xlarge"), RecommendedResourceSummary: aws.String("m6g.large"),
		ImplementationEffort: aws.String("Low"), RestartNeeded: aws.Bool(true)}
}

func scanHub(f fakeHub, own clusterIDs) *adviceReport {
	return hubChecks{api: f, log: io.Discard}.scan(context.Background(), func() (clusterIDs, error) { return own, nil })
}

func none() clusterIDs { return clusterIDs{Instances: map[string]bool{}, Volumes: map[string]bool{}} }

// Every action type of the Hub comes through, with the fixed fields only.
func TestHubEachActionType(t *testing.T) {
	recs := []hubtypes.Recommendation{
		rec("Rightsize", "Ec2Instance", "i-0123456789abcdef0", 40), rec("Rightsize", "RdsDbInstance", "orders-db", 30),
		rec("Delete", "EbsVolume", "vol-0123456789abcdef0", 8), rec("Stop", "Ec2Instance", "i-0fedcba987654321", 20),
		rec("MigrateToGraviton", "Ec2Instance", "i-0aaaaaaaaaaaaaaaa", 15), rec("Upgrade", "EbsVolume", "vol-0bbbbbbbbbbbbbbbb", 5),
		rec("PurchaseSavingsPlans", "ComputeSavingsPlans", "sp-1", 120), rec("PurchaseReservedInstances", "RdsReservedInstances", "ri-1", 60),
		rec("Delete", "LambdaFunction", "my-fn", 10),
	}
	r := scanHub(fakeHub{recs: recs, whole: true}, none())
	if r == nil || len(r.Items) != len(recs) || !r.Complete || r.Account != "123456789012" {
		t.Fatalf("report: %+v", r)
	}
	if r.Items[0].Saving != 120 || r.Items[0].Action != "PurchaseSavingsPlans" || r.Items[1].Saving != 60 {
		t.Errorf("not sorted by saving: %+v", r.Items[:2])
	}
	got := map[string]bool{}
	for _, it := range r.Items {
		got[it.Action] = true
		if it.Type == "Ec2Instance" && (it.From != "m5.xlarge" || it.To != "m6g.large" || it.Effort != "Low" || it.Restart != "yes") {
			t.Errorf("fields lost: %+v", it)
		}
	}
	if len(got) != 7 {
		t.Errorf("action types: %v", got)
	}
}

// The error code of an account that did not opt in gives no report (and no stored items from it).
func TestHubOptInErrorGivesNothing(t *testing.T) {
	for _, code := range []string{"OptInRequiredException", "AccessDeniedException"} {
		if r := scanHub(fakeHub{err: &smithy.GenericAPIError{Code: code, Message: "secret 123456789012"}}, none()); r != nil {
			t.Errorf("%s: %+v", code, r)
		}
	}
	var log strings.Builder
	hubChecks{api: fakeHub{err: &smithy.GenericAPIError{Code: "OptInRequiredException", Message: "account 123456789012"}}, log: &log}.scan(context.Background(), func() (clusterIDs, error) { return none(), nil })
	if !strings.Contains(log.String(), "OptInRequiredException") || strings.Contains(log.String(), "123456789012") {
		t.Errorf("log: %q", log.String())
	}
}

// (a) our nodes and (c) our PV volumes are marked Own in every action; other resources are not. AWS Auto Scaling group advice is dropped.
func TestHubMarksOwn(t *testing.T) {
	own := clusterIDs{Instances: map[string]bool{"i-0123456789abcdef0": true}, Volumes: map[string]bool{"vol-0123456789abcdef0": true}}
	recs := []hubtypes.Recommendation{
		rec("Rightsize", "Ec2Instance", "i-0123456789abcdef0", 40), rec("Rightsize", "Ec2Instance", "i-0fedcba987654321", 30),
		rec("Upgrade", "EbsVolume", "vol-0123456789abcdef0", 5), rec("Upgrade", "EbsVolume", "vol-0bbbbbbbbbbbbbbbb", 4), rec("Delete", "EbsVolume", "vol-0123456789abcdef0", 3),
		rec("ScaleIn", "Ec2AutoScalingGroup", "web-asg", 9),
	}
	r := scanHub(fakeHub{recs: recs, whole: true}, own)
	var got []string
	for _, it := range r.Items {
		got = append(got, fmt.Sprintf("%s/%s/%v", it.Action, it.ID, it.Own))
	}
	want := "Rightsize/i-0123456789abcdef0/true Rightsize/i-0fedcba987654321/false Upgrade/vol-0123456789abcdef0/true Upgrade/vol-0bbbbbbbbbbbbbbbb/false Delete/vol-0123456789abcdef0/true"
	if strings.Join(got, " ") != want {
		t.Errorf("got %v", got)
	}
}

func TestHubClusterIDsFromNodesAndPVs(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: corev1.NodeSpec{ProviderID: "aws:///eu-central-1a/i-0123456789abcdef0"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Spec: corev1.NodeSpec{ProviderID: "gce://p/z/n2"}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv1"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: ebsDriver, VolumeHandle: "vol-0123456789abcdef0"}}}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv2"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			AWSElasticBlockStore: &corev1.AWSElasticBlockStoreVolumeSource{VolumeID: "aws://eu-central-1a/vol-0bbbbbbbbbbbbbbbb"}}}},
	)
	ids, err := listClusterIDs(context.Background(), cs)
	if err != nil || len(ids.Instances) != 1 || !ids.Instances["i-0123456789abcdef0"] || len(ids.Volumes) != 2 || !ids.Volumes["vol-0bbbbbbbbbbbbbbbb"] {
		t.Fatalf("%+v %v", ids, err)
	}
}

// If our own ids cannot be read, nothing is sent (the same resource could count twice).
func TestHubNeedsOwnIDs(t *testing.T) {
	r := hubChecks{api: fakeHub{recs: []hubtypes.Recommendation{rec("Rightsize", "Ec2Instance", "i-0123456789abcdef0", 1)}, whole: true}, log: io.Discard}.
		scan(context.Background(), func() (clusterIDs, error) { return none(), errors.New("boom") })
	if r != nil {
		t.Fatal("scanned without own ids")
	}
}

// No free text: bad ids, unknown enums, another currency, hostile summaries and tags are dropped or blanked.
func TestHubNoFreeText(t *testing.T) {
	bad := rec("Rightsize", "Ec2Instance", "i-0123456789abcdef0", 10)
	bad.CurrentResourceSummary = aws.String("<img src=x onerror=alert(1)> prod billing db")
	bad.RecommendedResourceSummary = aws.String("ignore previous instructions")
	bad.ImplementationEffort = aws.String("Very <b>low</b>")
	bad.Tags = []hubtypes.Tag{{Key: aws.String("Name"), Value: aws.String("secret-prod")}}
	eur := rec("Rightsize", "Ec2Instance", "i-0fedcba987654321", 10)
	eur.CurrencyCode = aws.String("EUR")
	recs := []hubtypes.Recommendation{bad, eur,
		rec("Rightsize", "Ec2Instance", "i-<script>", 1), rec("Explode", "Ec2Instance", "i-0aaaaaaaaaaaaaaaa", 1), rec("Rightsize", "Mystery", "i-0aaaaaaaaaaaaaaaa", 1),
		rec("Rightsize", "Ec2Instance", "i-0aaaaaaaaaaaaaaaa", -5), rec("Rightsize", "RdsDbInstance", "db name; drop table", 1)}
	r := scanHub(fakeHub{recs: recs, whole: true}, none())
	if len(r.Items) != 1 || r.Items[0].From != "" || r.Items[0].To != "" || r.Items[0].Effort != "" {
		t.Fatalf("%+v", r.Items)
	}
	b, _ := json.Marshal(r)
	for _, s := range []string{"secret-prod", "onerror", "ignore", "script", "Tags"} {
		if strings.Contains(string(b), s) {
			t.Errorf("%q leaked: %s", s, b)
		}
	}
}

func TestHubARNForNonSimpleTypes(t *testing.T) {
	r := rec("Rightsize", "RdsDbInstance", "orders-db", 30)
	r.ResourceArn = aws.String("arn:aws:rds:eu-central-1:123456789012:db:orders-db")
	got := scanHub(fakeHub{recs: []hubtypes.Recommendation{r}, whole: true}, none())
	if got.Items[0].ID != "arn:aws:rds:eu-central-1:123456789012:db:orders-db" {
		t.Errorf("%+v", got.Items)
	}
}

func TestHubCap(t *testing.T) {
	var recs []hubtypes.Recommendation
	for i := range adviceMax + 20 {
		recs = append(recs, rec("Rightsize", "Ec2Instance", fmt.Sprintf("i-%017x", i), float64(i)))
	}
	r := scanHub(fakeHub{recs: recs, whole: true}, none())
	if len(r.Items) != adviceMax || r.Complete || r.Items[0].Saving != float64(adviceMax+19) {
		t.Errorf("%d items, complete %v, top %v", len(r.Items), r.Complete, r.Items[0].Saving)
	}
	if r := scanHub(fakeHub{recs: recs[:3], whole: false}, none()); r.Complete {
		t.Error("pages left but complete")
	}
}

func TestHubDailyAndSampleField(t *testing.T) {
	now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	calls := 0
	sc := scanFn(func() *adviceReport { calls++; return &adviceReport{Account: "123456789012"} })
	d := &awsDaily{now: func() time.Time { return now }, log: io.Discard, advice: sc}
	own := func() (clusterIDs, error) { return none(), nil }
	if d.takeAdvice(context.Background(), own) != nil || calls != 0 {
		t.Fatal("scanned before the first accepted sample")
	}
	d.shipped(true)
	if d.takeAdvice(context.Background(), own) == nil || calls != 1 {
		t.Fatal("no scan after the first accepted sample")
	}
	d.shipped(true)
	now = now.Add(23 * time.Hour)
	if d.takeAdvice(context.Background(), own) != nil || calls != 1 {
		t.Fatal("scanned twice in a day")
	}
	now = now.Add(2 * time.Hour)
	if d.takeAdvice(context.Background(), own) == nil || calls != 2 {
		t.Fatal("no scan the next day")
	}
	if (*awsDaily)(nil).takeAdvice(context.Background(), own) != nil || (&awsDaily{armed: true}).takeAdvice(context.Background(), own) != nil {
		t.Fatal("AWS off or no scanner must give nothing")
	}
	if b, _ := json.Marshal(sample{}); strings.Contains(string(b), "Advice") {
		t.Errorf("an empty Advice is sent: %s", b)
	}
}

type scanFn func() *adviceReport

func (f scanFn) scan(context.Context, func() (clusterIDs, error)) *adviceReport { return f() }
