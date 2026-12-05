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

	corev1 "k8s.io/api/core/v1"
)

// Spec 048: Oracle Cloud Advisor's own cost advice, once a day. Two list calls (categories, then resource actions of the cost category), see cloud_oci.go.
// Cloud Advisor needs about 7 days of data before it advises; an empty answer in the first week is normal.
// The agent sends the action "Review", a type word taken from the resource's own OCID, the OCID, the region word of the OCID and Oracle's estimate.
// Never a resource name, a tag, a description or any other free text. The action word is always Review: Oracle does not document a fixed list of
// recommendation names or action types (the only action type is a knowledge-base link), so no Stop or Delete is guessed. Nothing is changed or deleted.

const ociScanTime = 2 * time.Minute

var (
	ociID       = regexp.MustCompile(`^ocid1\.([a-z0-9]{1,32})\.oc[0-9]{1,2}\.([a-z0-9-]{0,32})\.[a-z0-9]{10,100}$`)
	ociInstance = regexp.MustCompile(`^ocid1\.instance\.oc[0-9]{1,2}\.[a-z0-9-]{0,32}\.[a-z0-9]{10,100}$`)
)

const ociBVDriver = "blockvolume.csi.oraclecloud.com"

// ociTypes names the resource types the report knows, by the type word inside the OCID; any other becomes OciResource.
var ociTypes = map[string]string{
	"instance": "OciInstance", "volume": "OciVolume", "bootvolume": "OciBootVolume", "loadbalancer": "OciLoadBalancer",
	"dbsystem": "OciDatabase", "autonomousdatabase": "OciDatabase", "vmcluster": "OciDatabase", "cloudvmcluster": "OciDatabase",
}

// ociAPI is the seam for tests.
type ociAPI interface {
	Actions(ctx context.Context) (actions []ociAction, whole bool, err error)
}

type ociAdviceChecks struct {
	api  ociAPI
	comp string
	log  io.Writer
}

// ociConvert applies the rules of spec 048: only a valid OCID goes out; a resource with several actions keeps the largest saving (they overlap);
// no amount, no item. Nodes and PV volumes of this cluster are marked Own.
// shortcut: boot volumes of our nodes are NOT marked Own. A boot volume OCID holds no instance OCID, and the Cloud Advisor resource action has no documented
// parent field (the SDK's metadata is free-form, per recommendation). Linking needs inspect on instances or boot-volume-attachments, outside the
// read-only policy `read optimizer-api-family`. Guessing would hide real advice. Upgrade when Oracle documents a parent link, or by a separate approved permission.
func ociConvert(actions []ociAction, own clusterIDs) (items []adviceItem) {
	at := map[string]int{}
	for _, a := range actions {
		m := ociID.FindStringSubmatch(a.ResourceID)
		if m == nil || len(a.ResourceID) > 300 || math.IsNaN(a.Saving) || math.IsInf(a.Saving, 0) || a.Saving <= 0 || a.Saving > 1e9 {
			continue
		}
		sv := math.Round(a.Saving*100) / 100
		if i, ok := at[a.ResourceID]; ok {
			items[i].Saving = max(items[i].Saving, sv)
			continue
		}
		typ, region := ociTypes[m[1]], m[2]
		if typ == "" {
			typ = "OciResource"
		}
		if region == "" {
			region = "global"
		}
		at[a.ResourceID] = len(items)
		items = append(items, adviceItem{Action: "Review", Type: typ, ID: a.ResourceID, Region: region, Saving: sv,
			Own: (typ == "OciInstance" && own.Instances[a.ResourceID]) || (typ == "OciVolume" && own.Volumes[a.ResourceID])})
	}
	return items
}

func (c ociAdviceChecks) scan(ctx context.Context, own func() (clusterIDs, error)) *adviceReport {
	ctx, cancel := context.WithTimeout(ctx, ociScanTime)
	defer cancel()
	ids, err := own()
	if err != nil { // without our own ids the same resource could be counted twice: skip today
		fmt.Fprintln(c.log, "phrontis agent: Oracle advice: cannot list nodes and volumes:", err)
		return nil
	}
	acts, whole, err := c.api.Actions(ctx)
	if err != nil {
		fmt.Fprintln(c.log, "phrontis agent: Oracle advice:", codeOf(err)) // the code only
		return nil
	}
	items := ociConvert(acts, ids)
	slices.SortStableFunc(items, func(a, b adviceItem) int { return cmp.Compare(b.Saving, a.Saving) })
	if len(items) > adviceMax {
		items, whole = items[:adviceMax], false
	}
	fmt.Fprintf(c.log, "phrontis agent: Oracle advice: %d items\n", len(items))
	return &adviceReport{Cloud: "oci", Account: c.comp, Complete: whole, Items: items}
}

// ociNodeID is the instance OCID of a node's providerID (OKE puts the OCID there, with or without an oci:// prefix), or "".
func ociNodeID(providerID string) string {
	return ociInstance.FindString(strings.TrimPrefix(providerID, "oci://"))
}

// ociPVVolume is the volume OCID of a PersistentVolume of the Block Volume CSI driver, or "".
func ociPVVolume(pv corev1.PersistentVolume) string {
	if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == ociBVDriver {
		if m := ociID.FindStringSubmatch(pv.Spec.CSI.VolumeHandle); m != nil && m[1] == "volume" {
			return pv.Spec.CSI.VolumeHandle
		}
	}
	return ""
}
