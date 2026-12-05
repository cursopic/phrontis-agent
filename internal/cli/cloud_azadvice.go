package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/advisor/armadvisor"
	corev1 "k8s.io/api/core/v1"
)

// Spec 048: Azure Advisor's own cost advice, once a day. One read: the cost recommendations of the agent's subscription
// (https://learn.microsoft.com/en-us/rest/api/advisor/recommendations/list, api-version 2025-01-01, $filter Category eq 'Cost').
// The agent sends an action, a type word, the resource id, Advisor's monthly estimate in USD and two short SKU names. Never a name, a
// description, a tag or any free text: Advisor's own text (label, shortDescription, impactedValue) is not read. Nothing is bought or changed.

// The kinds of cost recommendation, by the recommendation-type GUIDs listed on
// https://learn.microsoft.com/en-us/azure/advisor/advisor-reference-cost-recommendations (checked 2026-11-28).
var (
	azReduce = []string{
		"e10b1381-5f0a-47ff-8c7b-37bd13d7c974", // right-size or shut down underutilized virtual machines
		"94aea435-ef39-493f-a547-8408092c22a7", // the same for virtual machine scale sets
	}
	azCommit = []string{ // "Consider ... reserved instance" for 21 services, and the savings plan: shown only
		"5b8ddf04-be28-44ec-ab2c-a63a34d1de13", "10aedd06-621e-4b4f-a45c-5256573e0191", "1b8c5187-32a6-4a2f-8ca1-b0b7d6ce9e86", "0d524e8d-4cfd-4db5-9f91-8b4bb5235a8e",
		"3f6c5689-6a05-4896-a6e0-c6f8a22a44c2", "407b6ad6-8e0b-40e7-9384-643520cae0ed", "0eb54047-acd9-4f26-8ffb-8cec713782d6", "0169a2e1-c7bf-4c37-90b8-0714811c82d3",
		"a205074f-8049-48b3-903f-556f5e530ae3", "a8fd63ce-4600-43eb-af33-a6d5481f5930", "32755df6-aa2f-48d7-9ab7-92b8a80352ea", "dadc1876-61e3-42fc-a70e-e863bbc460b6",
		"06ad499a-0952-48d3-b061-ec81c9cabb8b", "148cdd60-97e8-426b-a7b9-141b7cb4bc2f", "8ee30d6b-2c73-452a-b4ad-e4386cd6f7d0", "84b1a508-fc21-49da-979e-96894f1665df",
		"89515250-1243-43d1-b4e7-f9437cedffd8", "680a5388-28aa-44e8-88af-32e3598dc869", "885cd4f5-dfa0-4d68-bbfd-00f89fc2b69c", "db621e98-4a20-4942-b174-c455dc71dbae",
		"9ed827e8-2a1c-45f3-93f0-df6962034a33",
	}
)

// azAdviceID is an Azure resource id, or a bare subscription id (the reservation advice). Lowercase only; the caller lowercases first.
// A resource id longer than 300 characters is dropped.
var azAdviceID = regexp.MustCompile(`^/subscriptions/` + azGUID + `(/resourcegroups/[a-z0-9_][a-z0-9_.()-]{0,89}/providers/[a-z0-9][a-z0-9.]{0,63}(/[a-z0-9][a-z0-9_.()-]{0,79}){2,10})?$`)

var azSKU = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`) // standard_d8s_v3, lowercased

// azRec is what the SDK adapter takes from a recommendation: only the fields below, as plain strings.
type azRec struct {
	TypeID, ResourceID        string
	Currency, Monthly, Annual string // savingsCurrency, savingsAmount, annualSavingsAmount
	CurrentSKU, TargetSKU     string
}

// azAdvisorAPI is the seam for tests; whole is false when pages were left.
type azAdvisorAPI interface {
	Recs(ctx context.Context) (recs []azRec, whole bool, err error)
}

// azTypes maps the "provider/type" of a resource id to the type word the server stores.
var azTypes = map[string]string{
	"microsoft.compute/virtualmachines":         "AzureVm",
	"microsoft.compute/virtualmachinescalesets": "AzureVmss",
	"microsoft.compute/disks":                   "AzureDisk",
}

func azType(id string) string {
	parts := strings.Split(strings.TrimPrefix(id, "/"), "/") // subscriptions, guid, resourcegroups, rg, providers, ns, type, name...
	if len(parts) == 2 {
		return "AzureSubscription"
	}
	if len(parts) >= 8 {
		if t := azTypes[parts[5]+"/"+parts[6]]; t != "" {
			return t
		}
	}
	return "AzureResource"
}

func azFloat(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1e9
}

// azConvert applies the rules of spec 048. Only plain, known values go out. A recommendation is dropped when its id is not an id of this
// subscription, or (outside the reservation advice) when Advisor gives no USD estimate. Nodes and PV disks of this cluster are marked Own.
func azConvert(recs []azRec, sub string, own clusterIDs) (items []adviceItem) {
	seen := map[string]bool{}
	for _, r := range recs {
		id := strings.ToLower(r.ResourceID)
		if len(id) > 300 || !azAdviceID.MatchString(id) || !strings.HasPrefix(id, "/subscriptions/"+sub) || seen[id] {
			continue
		}
		typ := azType(id)
		commit := slices.Contains(azCommit, strings.ToLower(r.TypeID))
		if (typ == "AzureSubscription") != commit { // the reservation advice sits on the subscription, and only it does; all of it is one item (one row key)
			continue
		}
		it := adviceItem{Type: typ, ID: id, Region: "global"}
		switch {
		case commit:
			it.Action = "Commit" // no amount: reservation savings are per term and overlap with the rest
		default:
			it.Action = "Review"
			if slices.Contains(azReduce, strings.ToLower(r.TypeID)) {
				it.Action = "Reduce"
			}
			sv, ok := azFloat(r.Monthly)
			if !ok {
				if a, aok := azFloat(r.Annual); aok {
					sv, ok = a/12, true
				}
			}
			if !ok || strings.ToUpper(r.Currency) != "USD" {
				continue
			}
			it.Saving = math.Round(sv*100) / 100
			if a, b := strings.ToLower(r.CurrentSKU), strings.ToLower(r.TargetSKU); azSKU.MatchString(a) && azSKU.MatchString(b) && it.Action == "Reduce" {
				it.From, it.To = a, b
			}
		}
		seen[id] = true
		it.Own = ((typ == "AzureVm" || typ == "AzureVmss") && own.Instances[id]) || (typ == "AzureDisk" && own.Volumes[id])
		items = append(items, it)
	}
	return items
}

type azAdviceChecks struct {
	api azAdvisorAPI
	sub string
	log io.Writer
}

const azAdviceTime = 2 * time.Minute

func (c azAdviceChecks) scan(ctx context.Context, own func() (clusterIDs, error)) *adviceReport {
	ctx, cancel := context.WithTimeout(ctx, azAdviceTime)
	defer cancel()
	ids, err := own()
	if err != nil { // without our own ids the same resource could be counted twice: skip today
		fmt.Fprintln(c.log, "phrontis agent: Azure advice: cannot list nodes and volumes:", err)
		return nil
	}
	recs, whole, err := c.api.Recs(ctx)
	if err != nil {
		fmt.Fprintln(c.log, "phrontis agent: Azure advice:", codeOf(err)) // the code only
		return nil
	}
	items := azConvert(recs, c.sub, ids)
	slices.SortStableFunc(items, func(a, b adviceItem) int { return cmp.Compare(b.Saving, a.Saving) })
	if len(items) > adviceMax {
		items, whole = items[:adviceMax], false
	}
	fmt.Fprintf(c.log, "phrontis agent: Azure advice: %d items\n", len(items))
	return &adviceReport{Cloud: "azure", Account: c.sub, Complete: whole, Items: items}
}

// Recs reads the cost recommendations, at most azMaxPages pages.
func (c *azureClients) Recs(ctx context.Context) (all []azRec, whole bool, err error) {
	pg := c.advisor.NewListPager(&armadvisor.RecommendationsClientListOptions{Filter: to.Ptr("Category eq 'Cost'")})
	for page := 0; pg.More(); page++ {
		if page >= azMaxPages {
			return all, false, nil
		}
		out, err := pg.NextPage(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, r := range out.Value {
			if r == nil || r.Properties == nil || r.Properties.Category == nil || *r.Properties.Category != armadvisor.CategoryCost {
				continue
			}
			p, x := r.Properties, r.Properties.ExtendedProperties
			ar := azRec{TypeID: strPtr(p.RecommendationTypeID), Currency: strPtr(x["savingsCurrency"]), Monthly: strPtr(x["savingsAmount"]),
				Annual: strPtr(x["annualSavingsAmount"]), CurrentSKU: strPtr(x["currentSku"]), TargetSKU: strPtr(x["targetSku"])}
			if p.ResourceMetadata != nil {
				ar.ResourceID = strPtr(p.ResourceMetadata.ResourceID)
			}
			all = append(all, ar)
		}
	}
	return all, true, nil
}

var azVMSSNode = regexp.MustCompile(`^(.*/virtualmachinescalesets/[^/]+)/virtualmachines/[^/]+$`)

// azNodeID turns a node's providerID (azure:///subscriptions/.../virtualMachines/<name>, or a scale set instance) into the id of the
// virtual machine, or of the scale set: Advisor advises the scale set, not its instances.
func azNodeID(providerID string) string {
	id := strings.ToLower(strings.TrimPrefix(providerID, "azure://"))
	if m := azVMSSNode.FindStringSubmatch(id); m != nil {
		id = m[1]
	}
	if !azAdviceID.MatchString(id) {
		return ""
	}
	return id
}

// azPVDisk is the disk id of a PersistentVolume that is an Azure disk (CSI driver or the in-tree volume), or "".
func azPVDisk(pv corev1.PersistentVolume) string {
	h := ""
	if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == azureDiskDriver {
		h = pv.Spec.CSI.VolumeHandle
	} else if pv.Spec.AzureDisk != nil {
		h = pv.Spec.AzureDisk.DataDiskURI
	}
	if h = strings.ToLower(h); azAdviceID.MatchString(h) {
		return h
	}
	return ""
}

const azureDiskDriver = "disk.csi.azure.com"

func strPtr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
