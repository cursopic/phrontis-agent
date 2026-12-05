package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/advisor/armadvisor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v7"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork/v8"

	"github.com/cursopic/phrontis/internal/perms"
)

// Spec 048: the agent reads Azure with the managed identity the customer gave its service account (AKS Microsoft Entra Workload ID,
// https://learn.microsoft.com/en-us/azure/aks/workload-identity-deploy-cluster). Like AWS (cloud_aws.go) it sends only the result of a daily
// test: which read groups work and, for a failed one, the error code. What to call comes from this file, never from the server.
// One cloud per agent: if the pod has an AWS identity, AWS wins.

// azGUID is a subscription id. Azure ids are case-insensitive, so every id is lowercased before it is checked or sent.
const azGUID = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

var azSubRe = regexp.MustCompile(`^` + azGUID + `$`)

// azureEnabled: the pod has workload identity (the AKS webhook sets the two variables) and the chart gave the subscription.
func azureEnabled(get func(string) string) bool {
	return get("AZURE_FEDERATED_TOKEN_FILE") != "" && get("AZURE_CLIENT_ID") != "" && azSubRe.MatchString(strings.ToLower(get("PHRONTIS_AZURE_SUBSCRIPTION_ID")))
}

// newCloudDaily is nil when the pod has no cloud identity.
func newCloudDaily(ctx context.Context, log io.Writer) *awsDaily {
	if d := newAWSDaily(ctx, log); d != nil {
		return d
	}
	if d := newAzureDaily(log); d != nil {
		return d
	}
	if d := newGCPDaily(ctx, log); d != nil {
		return d
	}
	return newOCIDaily(log)
}

func azureGroups() (out []string) {
	for _, r := range perms.AzureReads {
		out = append(out, r.Group)
	}
	return out
}

// newAzureDaily is nil when the pod has no Azure identity.
func newAzureDaily(log io.Writer) *awsDaily {
	if !azureEnabled(os.Getenv) {
		return nil
	}
	sub := strings.ToLower(os.Getenv("PHRONTIS_AZURE_SUBSCRIPTION_ID"))
	cred, err := azidentity.NewWorkloadIdentityCredential(nil) // reads AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: Azure is off:", codeOf(err))
		return nil
	}
	c, err := newAzureClients(sub, cred)
	if err != nil {
		fmt.Fprintln(log, "phrontis agent: Azure is off:", codeOf(err))
		return nil
	}
	return &awsDaily{label: "Azure", provider: "azure", api: c, groups: azureGroups(), now: time.Now, log: log,
		idle: azIdleChecks{api: c, sub: sub, log: log}, advice: azAdviceChecks{api: c, sub: sub, log: log}}
}

// azureClients is the SDK side: only list calls. It is the one value behind the test, the idle checks and the advice reads.
type azureClients struct {
	advisor *armadvisor.RecommendationsClient
	disks   *armcompute.DisksClient
	vms     *armcompute.VirtualMachinesClient
	ips     *armnetwork.PublicIPAddressesClient
	nics    *armnetwork.InterfacesClient
}

func newAzureClients(sub string, cred *azidentity.WorkloadIdentityCredential) (c *azureClients, err error) {
	c = &azureClients{}
	if c.advisor, err = armadvisor.NewRecommendationsClient(sub, cred, nil); err != nil {
		return nil, err
	}
	if c.disks, err = armcompute.NewDisksClient(sub, cred, nil); err != nil {
		return nil, err
	}
	if c.vms, err = armcompute.NewVirtualMachinesClient(sub, cred, nil); err != nil {
		return nil, err
	}
	if c.ips, err = armnetwork.NewPublicIPAddressesClient(sub, cred, nil); err != nil {
		return nil, err
	}
	if c.nics, err = armnetwork.NewInterfacesClient(sub, cred, nil); err != nil {
		return nil, err
	}
	return c, nil
}

// Probe is one cheap read per group: the first page only, and the answer is thrown away.
func (c *azureClients) Probe(ctx context.Context, group string) (err error) {
	switch group {
	case "advisor":
		_, err = c.advisor.NewListPager(&armadvisor.RecommendationsClientListOptions{Top: to.Ptr[int32](1), Filter: to.Ptr("Category eq 'Cost'")}).NextPage(ctx)
	case "disks":
		_, err = c.disks.NewListPager(nil).NextPage(ctx)
	case "public-ips":
		_, err = c.ips.NewListAllPager(nil).NextPage(ctx)
	case "network-interfaces":
		_, err = c.nics.NewListAllPager(nil).NextPage(ctx)
	case "virtual-machines":
		_, err = c.vms.NewListAllPager(nil).NextPage(ctx)
	default:
		err = errors.New("unknown group")
	}
	return err
}

const azMaxPages = 200 // a safety stop; a page is up to a thousand resources
