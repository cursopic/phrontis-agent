package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func serve(t *testing.T, files map[string]string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if file, ok := files[r.URL.Path]; ok {
			b, err := os.ReadFile("testdata/" + file)
			if err != nil {
				t.Error(err)
			}
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return &Client{AWSBase: srv.URL}
}

// Each idle kind is priced from its fixture row; Outposts, archive, regional-NAT, in-use and trust-store rows are not taken.
func TestAWSIdle(t *testing.T) {
	c := serve(t, map[string]string{
		"/offers/v1.0/aws/AmazonEC2/current/eu-central-1/index.csv": "aws-eu-central-1.csv",
		"/offers/v1.0/aws/AWSELB/current/eu-central-1/index.csv":    "aws-elb-eu-central-1.csv",
		"/offers/v1.0/aws/AmazonVPC/current/eu-central-1/index.csv": "aws-vpc-eu-central-1.csv",
	})
	got, err := c.AWSIdle(context.Background(), "eu-central-1")
	want := map[string]float64{IdleSnapshotGBMonth: 0.054, IdleNATHour: 0.052, IdleEIPHour: 0.005, IdleALBHour: 0.027, IdleNLBHour: 0.027}
	if err != nil || len(got) != len(want) {
		t.Fatalf("got %v, %v", got, err)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

// A source that is down leaves only its own kinds unpriced; nothing is guessed.
func TestAWSIdleMissingSource(t *testing.T) {
	c := serve(t, map[string]string{"/offers/v1.0/aws/AWSELB/current/eu-central-1/index.csv": "aws-elb-eu-central-1.csv"})
	got, err := c.AWSIdle(context.Background(), "eu-central-1")
	if err == nil || len(got) != 2 || got[IdleALBHour] != 0.027 || got[IdleNLBHour] != 0.027 {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := c.AWSIdle(context.Background(), "eu/../x"); err == nil || len(got) != 0 {
		t.Errorf("odd region: %v %v", got, err)
	}
}

func TestParseIdleEIP(t *testing.T) {
	hdr := "SKU,TermType,Unit,PricePerUnit,Currency,Location Type,usageType\n"
	row := func(price, ut string) string { return "x,OnDemand,Hrs," + price + ",USD,AWS Region," + ut + "\n" }
	if p, err := parseIdleEIP(strings.NewReader(hdr + row("0.005", "PublicIPv4:IdleAddress"))); err != nil || p != 0.005 { // us-east-1 has no prefix
		t.Errorf("us-east-1: %v %v", p, err)
	}
	for name, body := range map[string]string{
		"no row":         hdr + row("0.005", "EUC1-PublicIPv4:InUseAddress"),
		"two prices":     hdr + row("0.005", "EUC1-PublicIPv4:IdleAddress") + row("0.006", "EUC1-PublicIPv4:IdleAddress"),
		"not a number":   hdr + row("n/a", "EUC1-PublicIPv4:IdleAddress"),
		"zero":           hdr + row("0", "EUC1-PublicIPv4:IdleAddress"),
		"no header":      "x\n",
		"missing column": "SKU\n",
	} {
		if _, err := parseIdleEIP(strings.NewReader(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
