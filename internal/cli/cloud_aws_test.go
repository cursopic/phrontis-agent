package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/cursopic/phrontis/internal/perms"
)

type fakeAWS struct {
	fail  map[string]error
	calls []string
}

func (f *fakeAWS) Probe(_ context.Context, g string) error {
	f.calls = append(f.calls, g)
	return f.fail[g]
}

func TestAWSStatusKeepsOnlyCodes(t *testing.T) {
	secret := "arn:aws:iam::123456789012:role/x is not authorized: i-0abc"
	f := &fakeAWS{fail: map[string]error{
		"ec2-volumes":           &smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: secret},
		"rds":                   fmt.Errorf("operation error RDS: %w", &smithy.GenericAPIError{Code: "AccessDenied", Message: secret}),
		"cloudwatch":            errors.New(secret),
		"cost-optimization-hub": &smithy.GenericAPIError{Code: "bad code with spaces and an ARN " + secret},
		"elbv2":                 context.DeadlineExceeded,
	}}
	st := awsStatus(context.Background(), f, awsGroups(false, false))
	want := map[string]string{"ec2-volumes": "UnauthorizedOperation", "rds": "AccessDenied", "cloudwatch": "Error", "cost-optimization-hub": "Error", "elbv2": "Timeout"}
	if st.Provider != "aws" || len(st.Groups) != 11 || len(f.calls) != 11 {
		t.Fatalf("status %+v, calls %v: want aws and one call per each of 11 groups", st, f.calls)
	}
	for _, g := range st.Groups {
		if g.Code != want[g.Group] {
			t.Errorf("group %s code %q, want %q", g.Group, g.Code, want[g.Group])
		}
	}
	if b, _ := json.Marshal(st); strings.Contains(string(b), "123456789012") || strings.Contains(string(b), "i-0abc") {
		t.Errorf("the status carries a message or an id: %s", b)
	}
}

func TestAWSGroups(t *testing.T) {
	if n := len(awsGroups(false, false)); n != 11 || slices.Contains(awsGroups(false, false), "cost-explorer") {
		t.Errorf("without Cost Explorer: %v", awsGroups(false, false))
	}
	if g := awsGroups(true, false); len(g) != 12 || g[11] != "cost-explorer" {
		t.Errorf("with Cost Explorer: %v", g)
	}
	if g := awsGroups(false, true); len(g) != 12 || g[11] != "cost-anomalies" || slices.Contains(g, "cost-explorer") {
		t.Errorf("with the anomalies only: %v", g)
	}
	if g := awsGroups(true, true); len(g) != 13 {
		t.Errorf("with both: %v", g)
	}
}

// The real probe, pointed at a local server that refuses everything: each group makes exactly one request, none is unknown.
func TestSDKProbeOneRequestPerGroup(t *testing.T) {
	var reqs int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqs++
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	cfg := aws.Config{Region: "eu-west-1", BaseEndpoint: aws.String(srv.URL), RetryMaxAttempts: 1,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}, nil
		})}
	p := newSDKProbe(cfg)
	for _, r := range perms.AWSReads {
		before := reqs
		err := p.Probe(context.Background(), r.Group)
		if err == nil || err.Error() == "unknown group" || reqs != before+1 {
			t.Errorf("group %s: err %v, %d requests, want a refused call and 1 request", r.Group, err, reqs-before)
		}
	}
}

func TestAWSNoRegion(t *testing.T) {
	st := awsStatus(context.Background(), noRegion{}, awsGroups(false, false))
	if len(st.Groups) != 11 {
		t.Fatalf("%d groups", len(st.Groups))
	}
	for _, g := range st.Groups {
		if g.Code != "NoRegion" {
			t.Errorf("%s: %q, want NoRegion (not Error)", g.Group, g.Code)
		}
	}
}

func TestAWSEnabled(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for name, c := range map[string]struct {
		env  map[string]string
		want bool
	}{
		"none":         {nil, false},
		"irsa":         {map[string]string{"AWS_ROLE_ARN": "r", "AWS_WEB_IDENTITY_TOKEN_FILE": "/t"}, true},
		"role only":    {map[string]string{"AWS_ROLE_ARN": "r"}, false},
		"pod identity": {map[string]string{"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://169.254.170.23/v1/credentials"}, true},
	} {
		if got := awsEnabled(env(c.env)); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestAWSDailyOncePerDayAfterFirstSample(t *testing.T) {
	now := time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC)
	f := &fakeAWS{}
	d := &awsDaily{api: f, groups: []string{"rds"}, now: func() time.Time { return now }, log: &strings.Builder{}}
	if d.take(context.Background()) != nil || len(f.calls) != 0 {
		t.Fatal("AWS was called before the first accepted sample")
	}
	d.shipped(true)
	if d.take(context.Background()) == nil || len(f.calls) != 1 {
		t.Fatal("no test after the first accepted sample")
	}
	d.shipped(true)
	now = now.Add(23 * time.Hour)
	if d.take(context.Background()) != nil || len(f.calls) != 1 {
		t.Fatal("tested twice in one day")
	}
	now = now.Add(time.Hour)
	if d.take(context.Background()) == nil || len(f.calls) != 2 {
		t.Fatal("no test after a day")
	}
	var off *awsDaily
	if off.take(context.Background()) != nil {
		t.Fatal("AWS off must give nothing")
	}
	off.shipped(true)
}

// The sample of a pod without AWS has no Cloud field, so an API that does not know it still takes the sample.
func TestSampleCloudField(t *testing.T) {
	b, _ := json.Marshal(sample{})
	if strings.Contains(string(b), "Cloud") {
		t.Errorf("an empty Cloud is sent: %s", b)
	}
	cs, mc := agentFakes()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s Sample
		json.NewDecoder(r.Body).Decode(&s)
		if s.Cloud != nil {
			b, _ := json.Marshal(s.Cloud)
			bodies = append(bodies, string(b))
		} else {
			bodies = append(bodies, "")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	f := &fakeAWS{fail: map[string]error{"rds": &smithy.GenericAPIError{Code: "AccessDenied"}}}
	d := &awsDaily{api: f, groups: []string{"rds", "elbv2"}, now: time.Now, log: &strings.Builder{}}
	for range 3 {
		if err := shipOnce(context.Background(), cs, mc, srv.URL, "k", srv.Client(), &strings.Builder{}, &strings.Builder{}, &strings.Builder{}, d); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"", `{"Provider":"aws","Groups":[{"Group":"rds","Code":"AccessDenied"},{"Group":"elbv2"}]}`, ""}
	if !slices.Equal(bodies, want) {
		t.Errorf("Cloud per sample = %q, want %q (not before the first accepted sample, then once, then not again that day)", bodies, want)
	}
}
