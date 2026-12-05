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
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// S108 (spec 051): the cost anomalies that AWS Cost Anomaly Detection already found, once a day in the agent's pass. One read,
// GetAnomalies for the last 14 days with TotalImpact >= 1 USD, at most 5 pages (https://docs.aws.amazon.com/aws-cost-management/latest/APIReference/API_GetAnomalies.html).
// The agent sends dates, the service, up to 3 causes (service, region, usage type), the amounts in USD cents, the percent, the score and the feedback.
// Never LinkedAccount or LinkedAccountName. Any text is untrusted. Money is an estimate. It never creates or changes a monitor.

const (
	anomalyDays  = 14
	anomalyPages = 5 // at most 5 calls a day: the daily test does not call this group, the scan does (see awsDaily.take)
	anomalyMax   = 100
	anomalyCause = 3
	anomalyText  = 128
	anomalyTime  = 2 * time.Minute
	anomalyMin   = 1 // USD: the TotalImpact filter
	anomalyGroup = "cost-anomalies"
)

// anomalyCauseItem and anomalyItem must match store.AnomalyCause and store.AnomalyItem. Amounts are USD cents (estimates).
type anomalyCauseItem struct {
	Service, Region, UsageType string `json:",omitempty"`
}

type anomalyItem struct {
	ID, Start     string
	End           string `json:",omitempty"` // empty: the anomaly is still going
	Service       string
	Causes        []anomalyCauseItem `json:",omitempty"`
	ImpactCents   int64
	ActualCents   int64
	ExpectedCents int64
	Percent       *float64 `json:",omitempty"` // AWS sends none when the expected spend is 0
	Score         float64
	Feedback      string `json:",omitempty"`
}

// anomalyReport is the Anomalies field of a sample; it must match store.AnomalyReport.
type anomalyReport struct {
	Account string
	Items   []anomalyItem
}

var (
	anomalyID       = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	anomalyRegion   = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	anomalyUsage    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/ -]{0,127}$`)
	anomalyDate     = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}`)
	anomalyFeedback = []string{"YES", "NO", "PLANNED_ACTIVITY"}
)

// plainText is s when it is short and has no control character, else "".
func plainText(s string) string {
	if len(s) > anomalyText || !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return ""
	}
	return s
}

// cents is the USD amount in whole cents, rounded half away from zero; false for NaN, Inf or an amount no bill has.
func cents(usd float64) (int64, bool) {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 || usd > 1e9 {
		return 0, false
	}
	return int64(math.Round(usd * 100)), true
}

// awsDay is the date part of an AWS date string, if it is a real date.
func awsDay(s string) string {
	d := anomalyDate.FindString(s)
	if _, err := time.Parse("2006-01-02", d); err != nil {
		return ""
	}
	return d
}

// convertAnomalies applies the rules of S108: only plain, known values go out; an anomaly without a valid id, dates or amounts is dropped.
func convertAnomalies(in []cetypes.Anomaly) (items []anomalyItem) {
	for _, a := range in {
		id, start, end := aws.ToString(a.AnomalyId), awsDay(aws.ToString(a.AnomalyStartDate)), awsDay(aws.ToString(a.AnomalyEndDate))
		if !anomalyID.MatchString(id) || start == "" || (aws.ToString(a.AnomalyEndDate) != "" && end == "") || (end != "" && end < start) || a.Impact == nil {
			continue
		}
		impact, ok1 := cents(a.Impact.TotalImpact)
		actual, ok2 := cents(aws.ToFloat64(a.Impact.TotalActualSpend))
		expected, ok3 := cents(aws.ToFloat64(a.Impact.TotalExpectedSpend))
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		it := anomalyItem{ID: id, Start: start, End: end, Service: plainText(aws.ToString(a.DimensionValue)),
			ImpactCents: impact, ActualCents: actual, ExpectedCents: expected}
		if p := a.Impact.TotalImpactPercentage; p != nil && !math.IsNaN(*p) && !math.IsInf(*p, 0) && *p >= 0 && *p <= 1e9 {
			it.Percent = aws.Float64(math.Round(*p*10) / 10)
		}
		if a.AnomalyScore != nil {
			if s := a.AnomalyScore.MaxScore; !math.IsNaN(s) && !math.IsInf(s, 0) && s >= 0 && s <= 1000 {
				it.Score = math.Round(s*100) / 100
			}
		}
		if slices.Contains(anomalyFeedback, string(a.Feedback)) {
			it.Feedback = string(a.Feedback)
		}
		for _, c := range a.RootCauses { // LinkedAccount and LinkedAccountName are never read
			if len(it.Causes) == anomalyCause {
				break
			}
			rc := anomalyCauseItem{Service: plainText(aws.ToString(c.Service))}
			if r := aws.ToString(c.Region); anomalyRegion.MatchString(r) {
				rc.Region = r
			}
			if u := aws.ToString(c.UsageType); anomalyUsage.MatchString(u) {
				rc.UsageType = u
			}
			if rc != (anomalyCauseItem{}) {
				it.Causes = append(it.Causes, rc)
			}
		}
		items = append(items, it)
	}
	return items
}

// anomalyAPI is the seam for tests.
type anomalyAPI interface {
	Account(ctx context.Context) (string, error)
	// Anomalies reads at most anomalyPages pages of the anomalies that ended from start to end (both YYYY-MM-DD).
	Anomalies(ctx context.Context, start, end string) ([]cetypes.Anomaly, error)
}

// anomalyScanner is what awsDaily asks once a day; the string is the AWS error code of a failed read ("" when it worked).
type anomalyScanner interface {
	scan(ctx context.Context, now time.Time) (*anomalyReport, string)
}

type anomalyChecks struct {
	api anomalyAPI
	log io.Writer
}

func (c anomalyChecks) scan(ctx context.Context, now time.Time) (*anomalyReport, string) {
	ctx, cancel := context.WithTimeout(ctx, anomalyTime)
	defer cancel()
	acct, err := c.api.Account(ctx)
	if err != nil || acct == "" {
		fmt.Fprintln(c.log, "phrontis agent: AWS anomalies: no account:", codeOf(err))
		return nil, "Error"
	}
	end := now.UTC()
	all, err := c.api.Anomalies(ctx, end.AddDate(0, 0, -anomalyDays).Format("2006-01-02"), end.Format("2006-01-02"))
	if err != nil {
		code := codeOf(err)
		fmt.Fprintln(c.log, "phrontis agent: AWS anomalies:", code) // the code only
		return nil, code
	}
	items := convertAnomalies(all)
	slices.SortStableFunc(items, func(a, b anomalyItem) int { return cmp.Compare(b.ImpactCents, a.ImpactCents) })
	items = items[:min(len(items), anomalyMax)]
	fmt.Fprintf(c.log, "phrontis agent: AWS anomalies: %d items\n", len(items))
	return &anomalyReport{Account: acct, Items: items}, ""
}

type sdkAnomalies struct {
	ce  *costexplorer.Client
	sts *sts.Client
}

func (s sdkAnomalies) Account(ctx context.Context) (string, error) {
	out, err := s.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.Account), nil
}

func (s sdkAnomalies) Anomalies(ctx context.Context, start, end string) (all []cetypes.Anomaly, err error) {
	in := &costexplorer.GetAnomaliesInput{DateInterval: &cetypes.AnomalyDateInterval{StartDate: aws.String(start), EndDate: aws.String(end)},
		TotalImpact: &cetypes.TotalImpactFilter{NumericOperator: cetypes.NumericOperatorGreaterThanOrEqual, StartValue: anomalyMin},
		MaxResults:  aws.Int32(anomalyMax)}
	for range anomalyPages {
		out, err := s.ce.GetAnomalies(ctx, in)
		if err != nil {
			return nil, err
		}
		all = append(all, out.Anomalies...)
		if out.NextPageToken == nil {
			break
		}
		in.NextPageToken = out.NextPageToken
	}
	return all, nil
}
