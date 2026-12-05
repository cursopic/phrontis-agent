package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	corev1 "k8s.io/api/core/v1"
)

const (
	azSub   = "0a1b2c3d-1111-4222-8333-444455556666"
	azOther = "99999999-1111-4222-8333-444455556666"
)

func azID(rg, kind, name string) string {
	return fmt.Sprintf("/subscriptions/%s/resourcegroups/%s/providers/%s/%s", azSub, rg, kind, name)
}

func TestAzureEnabled(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	full := map[string]string{"AZURE_FEDERATED_TOKEN_FILE": "/var/run/token", "AZURE_CLIENT_ID": "c", "PHRONTIS_AZURE_SUBSCRIPTION_ID": strings.ToUpper(azSub)}
	if !azureEnabled(env(full)) {
		t.Error("workload identity and a subscription must enable it")
	}
	for _, drop := range []string{"AZURE_FEDERATED_TOKEN_FILE", "AZURE_CLIENT_ID", "PHRONTIS_AZURE_SUBSCRIPTION_ID"} {
		m := map[string]string{}
		for k, v := range full {
			if k != drop {
				m[k] = v
			}
		}
		if azureEnabled(env(m)) {
			t.Errorf("enabled without %s", drop)
		}
	}
	full["PHRONTIS_AZURE_SUBSCRIPTION_ID"] = "not-a-guid"
	if azureEnabled(env(full)) {
		t.Error("a subscription that is not a GUID enabled it")
	}
}

// The test sends error codes only: never the message, which holds the subscription, the resource group and the object id.
func TestAzureStatusCodesOnly(t *testing.T) {
	msg := "The client 'a1' with object id 'b2' does not have authorization over scope '/subscriptions/" + azSub + "'"
	f := fakeAzProbe{"advisor": &azcore.ResponseError{ErrorCode: "AuthorizationFailed", StatusCode: 403}, "disks": errors.New(msg),
		"public-ips": &azcore.ResponseError{ErrorCode: "has a space and a " + azSub}, "network-interfaces": context.DeadlineExceeded}
	st := awsStatus(context.Background(), f, azureGroups())
	got := map[string]string{}
	for _, g := range st.Groups {
		got[g.Group] = g.Code
	}
	want := map[string]string{"advisor": "AuthorizationFailed", "disks": "Error", "public-ips": "Error", "network-interfaces": "Timeout", "virtual-machines": ""}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("group %s code %q, want %q", k, got[k], v)
		}
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), azSub) || strings.Contains(string(b), "object id") {
		t.Errorf("status leaks text: %s", b)
	}
	if len(st.Groups) != 5 {
		t.Errorf("%d groups, want one per read: 5", len(st.Groups))
	}
}

type fakeAzProbe map[string]error

func (f fakeAzProbe) Probe(_ context.Context, g string) error { return f[g] }

func TestAzureNodeAndDiskIDs(t *testing.T) {
	vmss := azID("mc_rg_aks_westeurope", "microsoft.compute", "virtualmachinescalesets/aks-nodepool1-123-vmss")
	if got := azNodeID("azure://" + strings.Replace(vmss, "microsoft.compute/virtualmachinescalesets/aks-nodepool1-123-vmss", "Microsoft.Compute/virtualMachineScaleSets/aks-nodepool1-123-vmss/virtualMachines/3", 1)); got != vmss {
		t.Errorf("scale set node id %q, want %q", got, vmss)
	}
	vm := azID("rg", "microsoft.compute", "virtualmachines/node-1")
	if got := azNodeID("azure://" + strings.ToUpper(vm)); got != vm {
		t.Errorf("vm id %q, want %q", got, vm)
	}
	for _, bad := range []string{"", "aws:///eu-central-1a/i-0123456789abcdef0", "azure:///not/an/id", "azure://" + vm + "/../x"} {
		if got := azNodeID(bad); got != "" {
			t.Errorf("azNodeID(%q) = %q, want none", bad, got)
		}
	}
	disk := azID("mc_rg", "microsoft.compute", "disks/pvc-1")
	csi := corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: azureDiskDriver, VolumeHandle: strings.ToUpper(disk)}}}}
	intree := corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{AzureDisk: &corev1.AzureDiskVolumeSource{DataDiskURI: disk}}}}
	other := corev1.PersistentVolume{Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "ebs.csi.aws.com", VolumeHandle: disk}}}}
	if azPVDisk(csi) != disk || azPVDisk(intree) != disk || azPVDisk(other) != "" {
		t.Error("PV disk ids: want the CSI and in-tree Azure disks, and no other driver")
	}
}

const (
	typeReduce = "e10b1381-5f0a-47ff-8c7b-37bd13d7c974"
	typeDisk   = "48eda464-1485-4dcf-a674-d0905df5054a"
	typeVMRI   = "84b1a508-fc21-49da-979e-96894f1665df"
	typeSP     = "89515250-1243-43d1-b4e7-f9437cedffd8"
)

func TestAzureConvert(t *testing.T) {
	vm := azID("rg", "microsoft.compute", "virtualmachines/web-1")
	vmss := azID("mc_rg", "microsoft.compute", "virtualmachinescalesets/aks-pool-vmss")
	disk := azID("rg", "microsoft.compute", "disks/old")
	pvDisk := azID("mc_rg", "microsoft.compute", "disks/pvc-1")
	subID := "/subscriptions/" + azSub
	recs := []azRec{
		{TypeID: typeReduce, ResourceID: strings.ToUpper(vm), Currency: "USD", Monthly: "120.456", CurrentSKU: "Standard_D8s_v3", TargetSKU: "Standard_D2s_v3"},
		{TypeID: typeReduce, ResourceID: vmss, Currency: "USD", Annual: "1200"},                                                  // own: a node scale set; annual / 12
		{TypeID: typeDisk, ResourceID: disk, Currency: "USD", Monthly: "9.6"},                                                    // review
		{TypeID: typeDisk, ResourceID: pvDisk, Currency: "USD", Monthly: "5"},                                                    // own PV disk
		{TypeID: typeVMRI, ResourceID: subID, Currency: "EUR", Monthly: "999"},                                                   // commit: the amount is never sent
		{TypeID: typeSP, ResourceID: subID},                                                                                      // the same item again: one row
		{TypeID: typeReduce, ResourceID: azID("rg", "microsoft.compute", "virtualmachines/eur"), Currency: "EUR", Monthly: "50"}, // not USD
		{TypeID: typeReduce, ResourceID: azID("rg", "microsoft.compute", "virtualmachines/none"), Currency: "USD"},               // no amount
		{TypeID: typeReduce, ResourceID: azID("rg", "microsoft.compute", "virtualmachines/neg"), Currency: "USD", Monthly: "-4"},
		{TypeID: typeReduce, ResourceID: strings.Replace(vm, azSub, azOther, 1), Currency: "USD", Monthly: "10"},         // another subscription
		{TypeID: typeReduce, ResourceID: vm + "/../x; rm -rf", Currency: "USD", Monthly: "10"},                           // not an id
		{TypeID: typeReduce, ResourceID: subID, Currency: "USD", Monthly: "10"},                                          // a subscription id on a non-commit rec
		{TypeID: typeDisk, ResourceID: azID("rg", "microsoft.web", "serverfarms/Plan A"), Currency: "USD", Monthly: "3"}, // a space in a name
	}
	own := clusterIDs{Instances: map[string]bool{vmss: true}, Volumes: map[string]bool{pvDisk: true}}
	got := azConvert(recs, azSub, own)
	by := map[string]adviceItem{}
	for _, it := range got {
		by[it.ID] = it
	}
	if len(got) != 5 {
		t.Fatalf("%d items, want 5: %+v", len(got), got)
	}
	if it := by[vm]; it.Action != "Reduce" || it.Type != "AzureVm" || it.Saving != 120.46 || it.From != "standard_d8s_v3" || it.To != "standard_d2s_v3" || it.Own || it.Region != "global" {
		t.Errorf("vm item %+v", it)
	}
	if it := by[vmss]; it.Action != "Reduce" || it.Type != "AzureVmss" || it.Saving != 100 || !it.Own {
		t.Errorf("scale set item %+v", it)
	}
	if it := by[disk]; it.Action != "Review" || it.Type != "AzureDisk" || it.Saving != 9.6 || it.Own {
		t.Errorf("disk item %+v", it)
	}
	if it := by[pvDisk]; !it.Own {
		t.Errorf("a PV disk of this cluster must be Own: %+v", it)
	}
	if it := by[subID]; it.Action != "Commit" || it.Type != "AzureSubscription" || it.Saving != 0 || it.Own {
		t.Errorf("commit item %+v (Advisor's reservation amount must not be sent)", it)
	}
}

type fakeAdvisor struct {
	recs  []azRec
	whole bool
	err   error
}

func (f fakeAdvisor) Recs(context.Context) ([]azRec, bool, error) { return f.recs, f.whole, f.err }

func azOwn() (clusterIDs, error) { return clusterIDs{}, nil }

func TestAzureAdviceScan(t *testing.T) {
	var log strings.Builder
	secret := "secret-subscription-name"
	c := azAdviceChecks{api: fakeAdvisor{err: &azcore.ResponseError{ErrorCode: "AuthorizationFailed"}}, sub: azSub, log: &log}
	if c.scan(context.Background(), azOwn) != nil || !strings.Contains(log.String(), "AuthorizationFailed") {
		t.Errorf("an Advisor error gives no report and logs its code; log %q", log.String())
	}
	log.Reset()
	c.api = fakeAdvisor{err: errors.New(secret)}
	if c.scan(context.Background(), azOwn) != nil || strings.Contains(log.String(), secret) {
		t.Errorf("the message of an error must not be logged: %q", log.String())
	}
	if (azAdviceChecks{api: fakeAdvisor{whole: true}, sub: azSub, log: &log}).scan(context.Background(), func() (clusterIDs, error) { return clusterIDs{}, errors.New("x") }) != nil {
		t.Error("without the node and volume list there is no report")
	}
	var recs []azRec
	for i := 0; i < 600; i++ {
		recs = append(recs, azRec{TypeID: typeReduce, ResourceID: azID("rg", "microsoft.compute", fmt.Sprintf("virtualmachines/vm%d", i)), Currency: "USD", Monthly: fmt.Sprint(i + 1)})
	}
	rep := azAdviceChecks{api: fakeAdvisor{recs: recs, whole: true}, sub: azSub, log: &log}.scan(context.Background(), azOwn)
	if rep == nil || rep.Cloud != "azure" || rep.Account != azSub || len(rep.Items) != adviceMax || rep.Complete || rep.Items[0].Saving != 600 {
		t.Fatalf("report %+v: want 500 items, largest first, and not complete", rep)
	}
	ok := azAdviceChecks{api: fakeAdvisor{recs: recs[:3], whole: true}, sub: azSub, log: &log}.scan(context.Background(), azOwn)
	if ok == nil || !ok.Complete || len(ok.Items) != 3 {
		t.Errorf("a short complete read must be complete: %+v", ok)
	}
	b, _ := json.Marshal(ok)
	for _, k := range []string{`"Account"`, `"Items"`, `"Cloud":"azure"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("JSON %s lacks %s", b, k)
		}
	}
}

type fakeAzIdle struct {
	disks    []azDisk
	ips      []azIP
	diskErr  error
	ipErr    error
	manyDisk int
}

func (f fakeAzIdle) Disks(context.Context) ([]azDisk, error) { return f.disks, f.diskErr }
func (f fakeAzIdle) IPs(context.Context) ([]azIP, error)     { return f.ips, f.ipErr }

func TestAzureIdle(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -30)
	d := func(name string) azDisk {
		return azDisk{ID: azID("Rg", "Microsoft.Compute", "disks/"+name), Region: "WestEurope", Sku: "Premium_LRS", GiB: 128, Created: old, Unattached: true}
	}
	young := d("young")
	young.Created = now.AddDate(0, 0, -2)
	attached := d("attached")
	attached.Unattached = false
	pv := d("pvc-1")
	own := clusterIDs{Volumes: map[string]bool{strings.ToLower(pv.ID): true}}
	foreign := d("foreign")
	foreign.ID = strings.Replace(foreign.ID, azSub, azOther, 1)
	weird := d("we ird")
	asr := d("vm-1-asrreplica")
	badSku := d("badsku")
	badSku.Sku = "x; drop"
	ip := func(name, sku string) azIP {
		return azIP{ID: azID("rg", "microsoft.network", "publicipaddresses/"+name), Region: "westeurope", Sku: sku, Version: "IPv4", Alloc: "Static", State: "Succeeded"}
	}
	used, dyn, v6, global := ip("used", "Standard"), ip("dyn", "Basic"), ip("v6", "Standard"), ip("global", "Global")
	used.InUse = true
	dyn.Alloc = "Dynamic"
	v6.Version = "IPv6"
	api := fakeAzIdle{disks: []azDisk{d("a"), young, attached, pv, foreign, weird, asr, badSku}, ips: []azIP{ip("free1", "Standard"), ip("free2", "Basic"), used, dyn, v6, global}}
	var log strings.Builder
	rep := azIdleChecks{api: api, sub: azSub, log: &log}.scan(context.Background(), now, func() (clusterIDs, error) { return own, nil })
	if rep == nil || rep.Cloud != "azure" || rep.Account != azSub || len(rep.Kinds) != 2 {
		t.Fatalf("report %+v", rep)
	}
	var disks, pips []idleFinding
	for _, f := range rep.Findings {
		if f.Kind == "disk" {
			disks = append(disks, f)
		} else {
			pips = append(pips, f)
		}
	}
	if len(disks) != 2 || disks[0].GiB != 128 || disks[0].AgeDays != 30 || disks[0].Region != "westeurope" || disks[0].Sku != "Premium_LRS" || disks[0].ID != strings.ToLower(d("a").ID) || disks[1].Sku != "" {
		t.Errorf("disks %+v: want the old unattached one and the one with an unusable SKU name (no SKU sent)", disks)
	}
	if len(pips) != 2 || pips[0].Sku != "Standard" || pips[1].Sku != "Basic" {
		t.Errorf("public IPs %+v: want the two free static IPv4 addresses", pips)
	}
	b, _ := json.Marshal(rep)
	if strings.Contains(string(b), "Rg") || strings.Contains(string(b), "WestEurope") { // ids and regions are lowercased
		t.Errorf("an id or region was not lowercased: %s", b)
	}
	// a failed kind is not "read in full" and logs only its code
	log.Reset()
	api.diskErr = &azcore.ResponseError{ErrorCode: "AuthorizationFailed"}
	api.ipErr = errors.New("subscription " + azSub + " is secret")
	rep = azIdleChecks{api: api, sub: azSub, log: &log}.scan(context.Background(), now, azOwn)
	if len(rep.Kinds) != 0 || len(rep.Findings) != 0 || !strings.Contains(log.String(), "AuthorizationFailed") || strings.Contains(log.String(), azSub) {
		t.Errorf("failed kinds: %+v, log %q", rep, log.String())
	}
	if (azIdleChecks{api: api, sub: azSub, log: &log}).scan(context.Background(), now, func() (clusterIDs, error) { return clusterIDs{}, errors.New("x") }) != nil {
		t.Error("without the volume list there is no report")
	}
}

func TestAzureIdleCap(t *testing.T) {
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	var ds []azDisk
	for i := 0; i < 600; i++ {
		ds = append(ds, azDisk{ID: azID("rg", "microsoft.compute", fmt.Sprintf("disks/d%d", i)), Region: "westeurope", Unattached: true, Created: now.AddDate(0, 0, -20), GiB: 1})
	}
	rep := azIdleChecks{api: fakeAzIdle{disks: ds}, sub: azSub, log: &strings.Builder{}}.scan(context.Background(), now, azOwn)
	if len(rep.Findings) != idleMax {
		t.Errorf("%d findings, want the cap %d", len(rep.Findings), idleMax)
	}
	for _, k := range rep.Kinds {
		if k == "disk" {
			t.Error("a cut-short kind must not be reported as read in full")
		}
	}
}
