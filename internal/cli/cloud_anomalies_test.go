package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/smithy-go"

	"github.com/cursopic/phrontis/internal/perms"
)

type fakeAnomalies struct {
	list       []cetypes.Anomaly
	err        error
	start, end string
}

func (f *fakeAnomalies) Account(context.Context) (string, error) { return "123456789012", nil }
func (f *fakeAnomalies) Anomalies(_ context.Context, start, end string) ([]cetypes.Anomaly, error) {
	f.start, f.end = start, end
	return f.list, f.err
}

func anom(id string, impact float64) cetypes.Anomaly {
	return cetypes.Anomaly{AnomalyId: aws.String(id), AnomalyStartDate: aws.String("2026-11-26"), AnomalyEndDate: aws.String("2026-11-28"),
		DimensionValue: aws.String("Amazon Elastic Compute Cloud - Compute"), Feedback: cetypes.AnomalyFeedbackTypePlannedActivity,
		AnomalyScore: &cetypes.AnomalyScore{MaxScore: 0.824, CurrentScore: 0.5},
		Impact:       &cetypes.Impact{TotalImpact: impact, TotalActualSpend: aws.Float64(impact + 108), TotalExpectedSpend: aws.Float64(108), TotalImpactPercentage: aws.Float64(381.54)},
		RootCauses: []cetypes.RootCause{{Service: aws.String("Amazon EC2"), Region: aws.String("eu-central-1"), UsageType: aws.String("EUC1-BoxUsage:m5.large"),
			LinkedAccount: aws.String("999999999999"), LinkedAccountName: aws.String("secret team")}}}
}

func scanAnomalies(f *fakeAnomalies) (*anomalyReport, string) {
	return anomalyChecks{api: f, log: io.Discard}.scan(context.Background(), time.Date(2026, 11, 29, 8, 30, 0, 0, time.UTC))
}

func TestAnomaliesConvert(t *testing.T) {
	f := &fakeAnomalies{list: []cetypes.Anomaly{anom("a1", 412.005), anom("a2", 900), anom("bad id;", 50)}}
	zero := anom("a3", 150)
	zero.Impact.TotalExpectedSpend, zero.Impact.TotalImpactPercentage = aws.Float64(0), nil
	zero.AnomalyEndDate = nil
	f.list = append(f.list, zero)
	r, code := scanAnomalies(f)
	if r == nil || code != "" || r.Account != "123456789012" || len(r.Items) != 3 {
		t.Fatalf("report %+v, code %q: want 3 items (the bad id is dropped)", r, code)
	}
	if f.start != "2026-11-15" || f.end != "2026-11-29" {
		t.Errorf("interval %s to %s, want the last 14 days ending today (UTC)", f.start, f.end)
	}
	if r.Items[0].ID != "a2" || r.Items[1].ID != "a1" || r.Items[2].ID != "a3" {
		t.Errorf("not sorted by impact: %+v", r.Items)
	}
	a1 := r.Items[1]
	if a1.ImpactCents != 41201 || a1.ActualCents != 52001 || a1.ExpectedCents != 10800 || a1.Percent == nil || *a1.Percent != 381.5 || a1.Score != 0.82 || a1.Feedback != "PLANNED_ACTIVITY" ||
		a1.Start != "2026-11-26" || a1.End != "2026-11-28" || len(a1.Causes) != 1 || a1.Causes[0] != (anomalyCauseItem{"Amazon EC2", "eu-central-1", "EUC1-BoxUsage:m5.large"}) {
		t.Errorf("fields: %+v", a1)
	}
	if a3 := r.Items[2]; a3.ExpectedCents != 0 || a3.Percent != nil || a3.End != "" {
		t.Errorf("expected 0: %+v", a3)
	}
	b, _ := json.Marshal(r)
	for _, w := range []string{"999999999999", "secret team", "LinkedAccount"} {
		if strings.Contains(string(b), w) {
			t.Errorf("the report carries %q: %s", w, b)
		}
	}
	if strings.Contains(string(mustJSON(sample{})), "Anomalies") {
		t.Error("an empty Anomalies is sent")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestAnomaliesRoundsHalfAwayFromZero(t *testing.T) {
	for usd, want := range map[float64]int64{0.005: 1, 1.005: 100, 2.675: 268, 10.004: 1000, 0: 0} { // 1.005 is 1.00499999... in binary: Round(100.49999) = 100
		if got, ok := cents(usd); !ok || got != want {
			t.Errorf("cents(%v) = %d, %v, want %d", usd, got, ok, want)
		}
	}
	for _, bad := range []float64{-1, 2e9} {
		if _, ok := cents(bad); ok {
			t.Errorf("cents(%v) accepted", bad)
		}
	}
}

func TestAnomaliesUntrustedText(t *testing.T) {
	a := anom("a1", 200)
	a.DimensionValue = aws.String(strings.Repeat("x", 129))
	a.RootCauses = []cetypes.RootCause{{Service: aws.String("ok\nsvc"), Region: aws.String("EU West"), UsageType: aws.String("<script>")}, {Service: aws.String("S2")}, {Service: aws.String("S3")}, {Service: aws.String("S4")}}
	r, _ := scanAnomalies(&fakeAnomalies{list: []cetypes.Anomaly{a}})
	if len(r.Items) != 1 || r.Items[0].Service != "" || len(r.Items[0].Causes) != 3 || r.Items[0].Causes[0].Service != "S2" { // the empty cause is dropped, then three are kept
		t.Errorf("%+v", r.Items)
	}
	for _, c := range r.Items[0].Causes {
		if c.Region != "" || strings.ContainsAny(c.UsageType+c.Service, "\n<") {
			t.Errorf("cause %+v", c)
		}
	}
}

func TestAnomaliesDropsBadDatesAndAmounts(t *testing.T) {
	bad := func(f func(*cetypes.Anomaly)) cetypes.Anomaly { a := anom("b1", 100); f(&a); return a }
	r, _ := scanAnomalies(&fakeAnomalies{list: []cetypes.Anomaly{
		bad(func(a *cetypes.Anomaly) { a.AnomalyStartDate = aws.String("26 Nov") }),
		bad(func(a *cetypes.Anomaly) { a.AnomalyEndDate = aws.String("2026-13-40") }),
		bad(func(a *cetypes.Anomaly) { a.AnomalyEndDate = aws.String("2026-11-01") }), // ends before it starts
		bad(func(a *cetypes.Anomaly) { a.Impact = nil }),
		bad(func(a *cetypes.Anomaly) { a.Impact.TotalImpact = -5 }),
		bad(func(a *cetypes.Anomaly) { a.AnomalyId = aws.String(strings.Repeat("a", 65)) }),
		bad(func(a *cetypes.Anomaly) {
			a.AnomalyStartDate, a.AnomalyEndDate = aws.String("2026-11-26T00:00:00Z"), aws.String("2026-11-27T00:00:00Z")
		}), // kept: the date part
	}})
	if len(r.Items) != 1 || r.Items[0].Start != "2026-11-26" || r.Items[0].End != "2026-11-27" {
		t.Errorf("%+v", r.Items)
	}
}

func TestAnomaliesCapAndErrors(t *testing.T) {
	var list []cetypes.Anomaly
	for i := range anomalyMax + 20 {
		list = append(list, anom(fmt.Sprintf("id-%d", i), float64(i+1)))
	}
	r, _ := scanAnomalies(&fakeAnomalies{list: list})
	if len(r.Items) != anomalyMax || r.Items[0].ImpactCents != int64(anomalyMax+20)*100 {
		t.Errorf("%d items, top %d", len(r.Items), r.Items[0].ImpactCents)
	}
	var log strings.Builder
	r, code := anomalyChecks{api: &fakeAnomalies{err: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "account 123456789012 arn:aws:ce::123456789012:anomalymonitor/x"}}, log: &log}.
		scan(context.Background(), time.Now())
	if r != nil || code != "AccessDeniedException" || strings.Contains(log.String(), "123456789012") {
		t.Errorf("error: report %+v, code %q, log %q", r, code, log.String())
	}
	if r, code := scanAnomalies(&fakeAnomalies{err: errors.New("secret 123456789012")}); r != nil || code != "Error" {
		t.Errorf("plain error: %+v %q", r, code)
	}
}

// The real client against a local server: the filter, the interval, the page cap of 5 and the page token.
func TestSDKAnomaliesPagesFilterAndCap(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		fmt.Fprintf(w, `{"Anomalies":[{"AnomalyId":"id-%d","AnomalyStartDate":"2026-11-26","Impact":{"TotalImpact":5}}],"NextPageToken":"t%d"}`, len(bodies), len(bodies))
	}))
	defer srv.Close()
	cfg := aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), RetryMaxAttempts: 1,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}, nil
		})}
	s := sdkAnomalies{ce: costexplorer.NewFromConfig(cfg)}
	got, err := s.Anomalies(context.Background(), "2026-11-15", "2026-11-29")
	if err != nil || len(got) != anomalyPages || len(bodies) != anomalyPages {
		t.Fatalf("%d anomalies, %d requests, err %v: want %d pages and no more", len(got), len(bodies), err, anomalyPages)
	}
	first := bodies[0]
	ti, _ := first["TotalImpact"].(map[string]any)
	di, _ := first["DateInterval"].(map[string]any)
	if ti["NumericOperator"] != "GREATER_THAN_OR_EQUAL" || ti["StartValue"] != float64(1) || di["StartDate"] != "2026-11-15" || di["EndDate"] != "2026-11-29" {
		t.Errorf("request %v", first)
	}
	if bodies[1]["NextPageToken"] != "t1" || first["NextPageToken"] != nil {
		t.Errorf("tokens: first %v, second %v", first["NextPageToken"], bodies[1]["NextPageToken"])
	}
}

func TestAnomaliesDailyAndStatus(t *testing.T) {
	now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
	calls := 0
	sc := scanFnAnom(func() (*anomalyReport, string) { calls++; return &anomalyReport{Account: "123456789012"}, "" })
	f := &fakeAWS{}
	d := &awsDaily{api: f, groups: awsGroups(false, true), now: func() time.Time { return now }, log: io.Discard, anomalies: sc}
	ctx := context.Background()
	if d.takeAnomalies(ctx) != nil || calls != 0 {
		t.Fatal("scanned before the first accepted sample")
	}
	d.shipped(true)
	st := d.take(ctx)
	if d.takeAnomalies(ctx) == nil || calls != 1 {
		t.Fatal("no scan after the first accepted sample")
	}
	for _, c := range f.calls {
		if c == anomalyGroup {
			t.Error("the daily test called the anomalies group: that would be a sixth call")
		}
	}
	if len(st.Groups) != len(perms.AWSReads)-1 || st.Groups[len(st.Groups)-1] != (cloudGroup{Group: anomalyGroup}) {
		t.Errorf("status groups %+v: want the anomalies group last, with no code", st.Groups)
	}
	d.shipped(true)
	now = now.Add(23 * time.Hour)
	if d.takeAnomalies(ctx) != nil || calls != 1 {
		t.Fatal("scanned twice in a day")
	}
	now = now.Add(2 * time.Hour)
	d.take(ctx)
	if d.takeAnomalies(ctx) == nil || calls != 2 {
		t.Fatal("no scan the next day")
	}
	d.shipped(true)
	// A failed read puts its code in the status, and sends no report.
	d.anomalies = scanFnAnom(func() (*anomalyReport, string) { return nil, "AccessDeniedException" })
	now = now.Add(25 * time.Hour)
	st = d.take(ctx)
	if d.takeAnomalies(ctx) != nil || st.Groups[len(st.Groups)-1] != (cloudGroup{Group: anomalyGroup, Code: "AccessDeniedException"}) {
		t.Errorf("failed read: %+v", st.Groups)
	}
	if (*awsDaily)(nil).takeAnomalies(ctx) != nil || (&awsDaily{armed: true}).takeAnomalies(ctx) != nil {
		t.Fatal("AWS off or no scanner must give nothing")
	}
}

type scanFnAnom func() (*anomalyReport, string)

func (f scanFnAnom) scan(context.Context, time.Time) (*anomalyReport, string) { return f() }
