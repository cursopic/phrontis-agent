package cli

import (
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/common/auth"

	"github.com/cursopic/phrontis/internal/perms"
)

// Spec 048: the agent reads Oracle Cloud with the identity the customer gave its Kubernetes service account (OKE Workload Identity, enhanced clusters only:
// https://docs.oracle.com/en-us/iaas/Content/ContEng/Tasks/contenggrantingworkloadaccesstoresources.htm). Like the other clouds it sends only the result
// of a daily test: which read groups work and, for a failed one, a short error code. What to call comes from this file, never from the server.
// One cloud per agent: AWS, then Azure, then Google, then Oracle.
//
// Only the SDK's common and auth packages are used: the OKE workload identity signer and request signing. The generated service clients are not
// (the core package alone is very large); the one service read here, Cloud Advisor, is two GET calls, made over REST.

var (
	ociRegionRe = regexp.MustCompile(`^[a-z]{2}-[a-z]+(-[a-z]+)?-[0-9]{1,2}$`) // us-ashburn-1, uk-gov-london-1
	ociCompRe   = regexp.MustCompile(`^ocid1\.(compartment|tenancy)\.oc[0-9]{1,2}\.[a-z0-9-]{0,32}\.[a-z0-9]{10,100}$`)
)

// ociEnabled: the chart gave the region and the compartment (or tenancy) OCID; the home region is optional, but must be a region when given.
func ociEnabled(get func(string) string) bool {
	h := get("PHRONTIS_OCI_HOME_REGION")
	return ociRegionRe.MatchString(get("PHRONTIS_OCI_REGION")) && ociCompRe.MatchString(get("PHRONTIS_OCI_COMPARTMENT_ID")) && (h == "" || ociRegionRe.MatchString(h))
}

func ociGroups() (out []string) {
	for _, r := range perms.OCIReads {
		out = append(out, r.Group)
	}
	return out
}

// OCINotEnrolled is the code sent for that 404; the Settings page turns it into words (web/src/ocilogic.ts).
const OCINotEnrolled = "NotEnrolledOrNoAccess"

// ociError is a non-2xx answer of an Oracle API: the HTTP status and the "code" word of the body. The message is never kept.
type ociError struct {
	Code   int
	Reason string
}

func (e *ociError) Error() string { return fmt.Sprintf("Oracle API answered %d", e.Code) }

// ociCode reduces an Oracle API error to a short code, never its message: the code word when it is a plain word, else a word for the HTTP status;
// "" when err is not an Oracle API error.
func ociCode(err error) string {
	var ce *ociCallError
	if errors.As(err, &ce) {
		return ce.Code
	}
	var oe *ociError
	if !errors.As(err, &oe) {
		return ""
	}
	switch {
	case oe.Code == 404 && oe.Reason == "NotAuthorizedOrNotFound": // Oracle's answer when Cloud Advisor is not enabled or the policy does not apply
		return OCINotEnrolled
	case oe.Reason != "" && awsCode.MatchString(oe.Reason):
		return oe.Reason
	case oe.Code == 401:
		return "Unauthenticated"
	case oe.Code == 403:
		return "PermissionDenied"
	case oe.Code == 404:
		return "NotFound"
	case oe.Code == 429:
		return "TooManyRequests"
	}
	return fmt.Sprintf("HTTP%d", oe.Code)
}

// ociCallError is a failure inside the signed call before any HTTP status: Code is IdentityFailed, Timeout, Network or Error. The cause is kept for
// the agent's own log only; Error() is the code, so no SDK text can reach the server.
type ociCallError struct {
	Code  string
	cause error
}

func (e *ociCallError) Error() string { return e.Code }
func (e *ociCallError) Unwrap() error { return e.cause }

// ociIdentityError marks an error of the workload identity provider (token exchange, key or key id), see ociIdentityProv.
type ociIdentityError struct{ cause error }

func (e *ociIdentityError) Error() string { return "identity: " + e.cause.Error() }
func (e *ociIdentityError) Unwrap() error { return e.cause }

// ociIdentityProv tags the errors of the SDK's workload identity provider. The signer asks it for the key and the key id on every call and the SDK
// returns those errors unchanged, so the tag is the only way to tell an identity failure from a network one. SigningFailed is not separable: the
// SDK's signer returns its own errors untyped, so they stay "Error".
type ociIdentityProv struct{ common.ConfigurationProvider }

func (p ociIdentityProv) PrivateRSAKey() (*rsa.PrivateKey, error) {
	k, err := p.ConfigurationProvider.PrivateRSAKey()
	if err != nil {
		err = &ociIdentityError{err}
	}
	return k, err
}

func (p ociIdentityProv) KeyID() (string, error) {
	id, err := p.ConfigurationProvider.KeyID()
	if err != nil {
		err = &ociIdentityError{err}
	}
	return id, err
}

// Refreshable forwards the inner provider's answer: the SDK type-asserts the key provider to RefreshableConfigurationProvider and only then retries
// a 401 during token rotation. (The other optional interface the SDK asserts, PrivateKeySigner, is not implemented by the OKE provider.)
func (p ociIdentityProv) Refreshable() bool {
	r, ok := p.ConfigurationProvider.(common.RefreshableConfigurationProvider)
	return ok && r.Refreshable()
}

// ociCallCode names a failure of the signed call that has no HTTP status. Identity comes first: a token exchange that times out is still an identity failure.
func ociCallCode(err error) string {
	var ie *ociIdentityError
	var ne net.Error
	switch {
	case errors.As(err, &ie):
		return "IdentityFailed"
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return "Timeout"
	case errors.As(err, &ne):
		return "Network" // *net.OpError (dial) and *net.DNSError are net.Errors
	}
	return "Error"
}

var (
	ociLogOCID = regexp.MustCompile(`ocid1\.[A-Za-z0-9._-]+`)
	ociLogURL  = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://\S+`)
	ociLogLong = regexp.MustCompile(`[A-Za-z0-9_\-.=+/]{25,}`) // tokens, keys, fingerprints
)

// ociLogReason is the SDK error as one short line for the agent's stderr: the Go type, then the text without URLs, OCIDs or long token-like words.
func ociLogReason(err error) string {
	s := ociLogURL.ReplaceAllString(err.Error(), "<url>")
	s = ociLogOCID.ReplaceAllString(s, "<ocid>")
	s = ociLogLong.ReplaceAllString(s, "<x>")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 120 {
		s = s[:120]
	}
	inner := errors.Unwrap(err)
	if inner == nil {
		inner = err
	}
	return fmt.Sprintf("%T: %s", inner, s)
}

// newOCIDaily is nil when the chart gave no region and compartment.
func newOCIDaily(log io.Writer) *awsDaily {
	if !ociEnabled(os.Getenv) {
		return nil
	}
	region, home := os.Getenv("PHRONTIS_OCI_REGION"), os.Getenv("PHRONTIS_OCI_HOME_REGION")
	if home == "" {
		home = region
	}
	// The SDK's OKE provider reads these two variables. Its documentation page does not list them; the SDK source (oci-go-sdk v65 common/auth) does.
	for k, v := range map[string]string{"OCI_RESOURCE_PRINCIPAL_VERSION": "2.2", "OCI_RESOURCE_PRINCIPAL_REGION": region} {
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	prov, err := auth.OkeWorkloadIdentityConfigurationProvider() // one provider: it caches its own token
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: Oracle Cloud is off:", codeOf(err))
		return nil
	}
	bc, err := common.NewClientWithConfig(ociIdentityProv{prov})
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: Oracle Cloud is off:", codeOf(err))
		return nil
	}
	c := &ociClients{log: log, call: bc.Call, host: common.StringToRegion(home).EndpointForTemplate("optimizer", "https://optimizer.{region}.oci.{secondLevelDomain}"), comp: os.Getenv("PHRONTIS_OCI_COMPARTMENT_ID")}
	d := &awsDaily{label: "Oracle Cloud", provider: "oci", api: c, groups: ociGroups(), now: time.Now, log: log}
	d.advice = ociAdviceChecks{api: c, comp: c.comp, log: log}
	return d
}

// ociClients makes the GET calls of Cloud Advisor (API version 20200606), signed by the SDK. call is the SDK's signed call, or a plain HTTP client in tests.
type ociClients struct {
	call func(ctx context.Context, r *http.Request) (*http.Response, error)
	host string    // "https://optimizer.<home region>.oci.oraclecloud.com"
	comp string    // the compartment or tenancy OCID the policy covers
	log  io.Writer // the agent's stderr; nil in some tests
}

const (
	ociMaxPages = 20
	ociPageSize = 100
)

// get reads one JSON answer and returns the next-page token. A non-2xx answer becomes an *ociError (status and code word; the message is never used).
func (c *ociClients) get(ctx context.Context, path string, q url.Values, out any) (next string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.host+"/20200606"+path+"?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.call(ctx, req)
	if err != nil {
		ce := &ociCallError{Code: ociCallCode(err), cause: err}
		if c.log != nil {
			fmt.Fprintln(c.log, "phrontis agent: Oracle call failed:", ce.Code, ociLogReason(ce.cause))
		}
		return "", ce
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct{ Code string }
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		return "", &ociError{Code: resp.StatusCode, Reason: e.Code}
	}
	return resp.Header.Get("Opc-Next-Page"), json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// Probe is one cheap read per group: one category, thrown away.
func (c *ociClients) Probe(ctx context.Context, group string) (err error) {
	switch group {
	case "advisor":
		var sink json.RawMessage
		_, err = c.get(ctx, "/categories", url.Values{"compartmentId": {c.comp}, "compartmentIdInSubtree": {"true"}, "limit": {"1"}}, &sink)
	default:
		err = errors.New("unknown group")
	}
	return err
}

// ociAction is what is taken from one resource action of Cloud Advisor: the resource OCID and the monthly estimate. Nothing else is decoded:
// not the resource name, the compartment name, the metadata or the action's description (all text a customer can set).
type ociAction struct {
	ResourceID string
	Saving     float64
}

// Actions reads the pending, active resource actions of the cost category: the categories first (to learn which id is the cost one), then the actions,
// at most ociMaxPages pages; whole is false when pages were left. The category's name is matched here and never sent.
func (c *ociClients) Actions(ctx context.Context) (out []ociAction, whole bool, err error) {
	var cats struct{ Items []struct{ ID, Name string } }
	scope := url.Values{"compartmentId": {c.comp}, "compartmentIdInSubtree": {"true"}}
	catQ := url.Values{"lifecycleState": {"ACTIVE"}, "limit": {"100"}}
	for k, v := range scope {
		catQ[k] = v
	}
	if _, err = c.get(ctx, "/categories", catQ, &cats); err != nil {
		return nil, false, err
	}
	cost := map[string]bool{}
	for _, k := range cats.Items {
		if strings.Contains(strings.ToLower(k.Name), "cost") {
			cost[k.ID] = true
		}
	}
	q := url.Values{"status": {"PENDING"}, "lifecycleState": {"ACTIVE"}, "limit": {fmt.Sprint(ociPageSize)}}
	for k, v := range scope {
		q[k] = v
	}
	for range ociMaxPages {
		var page struct {
			Items []struct {
				CategoryID          string   `json:"categoryId"`
				ResourceID          string   `json:"resourceId"`
				EstimatedCostSaving *float64 `json:"estimatedCostSaving"`
			}
		}
		next, err := c.get(ctx, "/resourceActions", q, &page)
		if err != nil {
			return nil, false, err
		}
		for _, it := range page.Items {
			if cost[it.CategoryID] && it.EstimatedCostSaving != nil {
				out = append(out, ociAction{ResourceID: it.ResourceID, Saving: *it.EstimatedCostSaving})
			}
		}
		if next == "" {
			return out, true, nil
		}
		q.Set("page", next)
	}
	return out, false, nil
}
