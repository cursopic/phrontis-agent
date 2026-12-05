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

// Spec 048: Google Recommender's own cost advice, once a day. One list call per recommender and location
// (https://docs.cloud.google.com/recommender/docs/reference/rest/v1/projects.locations.recommenders.recommendations/list, filter stateInfo.state = ACTIVE;
// recommender ids from https://docs.cloud.google.com/recommender/docs/recommenders; the location of a recommender is a zone, a region or global, as in
// https://docs.cloud.google.com/compute/docs/instances/viewing-and-applying-idle-vm-recommendations).
// The agent sends an action, a type word, the full resource name from targetResources, the location word and Google's monthly estimate in USD
// (costProjection). Never a label, a description, a name from content or any free text. Nothing is changed or deleted.
//
// Quota: the free Recommender quota is 100 reads a day per Google organization, shared by everything that reads in it
// (https://docs.cloud.google.com/recommender/quotas). So: one pass a day; only the locations that hold resources; at most gcMaxReads reads in a pass
// (the connection test spends one more); a 429 is retried after a short wait, then the pass stops and the status says "quota".

const (
	gcMaxReads  = 60 // reads a pass may spend of the 100 a day
	gcPageSize  = 100
	gcScanTime  = 5 * time.Minute
	gcMonthSecs = 30 * 24 * 3600 // Google's cost projections cover a duration, usually 30 days; a month here is 30 days
)

// gcSpec is one recommender: where it is read and what a recommendation of it means.
type gcSpec struct{ id, scope, action, typ string }

var (
	gcInstanceIdle = gcSpec{"google.compute.instance.IdleResourceRecommender", "zone", "Stop", "GceVm"}
	gcDiskIdle     = gcSpec{"google.compute.disk.IdleResourceRecommender", "zone", "Delete", "GceDisk"}
	gcMachineType  = gcSpec{"google.compute.instance.MachineTypeRecommender", "zone", "Reduce", "GceVm"}
	gcAddressIdle  = gcSpec{"google.compute.address.IdleResourceRecommender", "region", "Delete", "GceAddress"}
	gcImageIdle    = gcSpec{"google.compute.image.IdleResourceRecommender", "global", "Delete", "GceImage"}
	gcSQLIdle      = gcSpec{"google.cloudsql.instance.IdleRecommender", "region", "Review", "CloudSql"}
	gcSQLOver      = gcSpec{"google.cloudsql.instance.OverprovisionedRecommender", "region", "Review", "CloudSql"}
	gcCommitment   = gcSpec{"google.compute.commitment.UsageCommitmentRecommender", "region", "Commit", "GcpProject"}
)

var (
	gcLocation = regexp.MustCompile(`^[a-z][a-z0-9-]{1,30}$`)
	gcTarget   = regexp.MustCompile(`^//[a-z][a-z0-9]{1,24}\.googleapis\.com/projects/[a-z][a-z0-9-]{4,28}[a-z0-9](/[a-z0-9][a-z0-9_.-]{0,62}){0,6}$`)
	gcOwnZone  = regexp.MustCompile(`/zones/([a-z][a-z0-9-]{1,30})/`)
	gcOwnReg   = regexp.MustCompile(`/regions/([a-z][a-z0-9-]{1,30})/`)
	gcZoneReg  = regexp.MustCompile(`^([a-z][a-z0-9-]*)-[a-z]$`)
	gcNode     = regexp.MustCompile(`^gce://([a-z][a-z0-9-]{4,28}[a-z0-9])/([a-z][a-z0-9-]{1,30})/([a-z0-9][a-z0-9-]{0,62})$`)
	gcPVHandle = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/(zones|regions)/[a-z][a-z0-9-]{1,30}/disks/[a-z0-9][a-z0-9-]{0,62}$`)
)

const gcPDDriver = "pd.csi.storage.gke.io"

// gcRec is what the SDK adapter takes from a recommendation: the target names and the cost, as plain values.
type gcRec struct {
	Targets       []string
	Cur, LCur     string // currency of cost and of costInLocalCurrency
	Units, LUnits int64
	Nanos, LNanos int32
	Secs          int64 // duration the cost covers
}

// gcpAPI is the seam for tests. Recs reads at most maxPages pages (each page is one read of the quota) and says how many it read and whether pages were left.
type gcpAPI interface {
	Locations(ctx context.Context) (disks, addrs []string, err error)
	Recs(ctx context.Context, location, recommender string, pageSize, maxPages int) (recs []gcRec, reads int, more bool, err error)
}

type gcStep struct {
	loc  string
	spec gcSpec
}

// gcPlan lists the reads in the order they are worth their quota: global first, then each region, then each zone.
func gcPlan(zones, regions []string) (out []gcStep) {
	out = append(out, gcStep{"global", gcImageIdle}, gcStep{"global", gcAddressIdle})
	for _, r := range regions {
		out = append(out, gcStep{r, gcAddressIdle}, gcStep{r, gcSQLIdle}, gcStep{r, gcSQLOver}, gcStep{r, gcCommitment})
	}
	for _, z := range zones {
		out = append(out, gcStep{z, gcInstanceIdle}, gcStep{z, gcDiskIdle}, gcStep{z, gcMachineType})
	}
	return out
}

// gcSaving is the monthly saving in USD from the cost projection (negative cost = saving). It uses the cost, or else the cost in the billing currency, only in USD;
// ok is false with no USD figure or no duration. An increase gives 0.
func gcSaving(r gcRec) (float64, bool) {
	if r.Secs <= 0 {
		return 0, false
	}
	for _, m := range []struct {
		cur string
		u   int64
		n   int32
	}{{r.Cur, r.Units, r.Nanos}, {r.LCur, r.LUnits, r.LNanos}} {
		if m.cur != "USD" {
			continue
		}
		v := -(float64(m.u) + float64(m.n)/1e9) * gcMonthSecs / float64(r.Secs)
		if math.IsNaN(v) || math.IsInf(v, 0) || v > 1e9 {
			return 0, false
		}
		return math.Max(v, 0), true
	}
	return 0, false
}

// gcConvert applies the rules of spec 048. The id is the first target name that is a name of this project; no USD figure drops the item (never a guess),
// except a commitment, which is shown without an amount, as one item for the project. Nodes and PV disks of this cluster are marked Own.
func gcConvert(recs []gcRec, st gcStep, project string, own clusterIDs, seen map[string]bool) (items []adviceItem) {
	for _, r := range recs {
		id := ""
		for _, t := range r.Targets {
			if len(t) <= 300 && gcTarget.MatchString(t) && strings.Contains(t, "/projects/"+project+"/") {
				id = t
				break
			}
		}
		it := adviceItem{Action: st.spec.action, Type: st.spec.typ, ID: id, Region: st.loc}
		if st.spec.action == "Commit" { // purchase advice overlaps itself and the rest: one row, no amount
			it.ID, it.Region = "//cloudresourcemanager.googleapis.com/projects/"+project, "global"
		} else {
			sv, ok := gcSaving(r)
			if id == "" || !ok || (sv == 0 && (it.Action == "Stop" || it.Action == "Delete")) {
				continue
			}
			if st.spec == gcMachineType && sv == 0 {
				it.Action = "Review"
			}
			it.Saving = math.Round(sv*100) / 100
		}
		if seen[it.ID] {
			continue
		}
		seen[it.ID] = true
		it.Own = (it.Type == "GceVm" && own.Instances[it.ID]) || (it.Type == "GceDisk" && own.Volumes[it.ID])
		items = append(items, it)
	}
	return items
}

type gcpAdviceChecks struct {
	api     gcpAPI
	project string
	log     io.Writer
	sleep   func(time.Duration)
	mark    func(group, code string) // the Recommender group of today's status, set to "quota" when the quota ran out
}

var gcBackoff = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

// recs is Recs with a wait and a retry on 429. Every attempt counts as a read.
func (c gcpAdviceChecks) recs(ctx context.Context, st gcStep, maxPages int) (recs []gcRec, reads int, more bool, err error) {
	for try := 0; ; try++ {
		r, n, m, err := c.api.Recs(ctx, st.loc, st.spec.id, gcPageSize, maxPages-reads)
		reads += max(n, 1)
		if gcpHTTP(err) != 429 || try == len(gcBackoff) || reads >= maxPages {
			return r, reads, m, err
		}
		c.sleep(gcBackoff[try])
	}
}

func (c gcpAdviceChecks) scan(ctx context.Context, own func() (clusterIDs, error)) *adviceReport {
	ctx, cancel := context.WithTimeout(ctx, gcScanTime)
	defer cancel()
	ids, err := own()
	if err != nil { // without our own ids the same resource could be counted twice: skip today
		fmt.Fprintln(c.log, "phrontis agent: Google advice: cannot list nodes and volumes:", err)
		return nil
	}
	disks, addrs, err := c.api.Locations(ctx)
	if err != nil {
		fmt.Fprintln(c.log, "phrontis agent: Google advice: locations:", gcpCode(err)) // the code only
		return nil
	}
	zones, regions := gcLocations(disks, addrs, ids)
	var items []adviceItem
	seen := map[string]bool{}
	complete, reads := true, 0
	for _, st := range gcPlan(zones, regions) {
		if reads >= gcMaxReads {
			complete = false
			fmt.Fprintf(c.log, "phrontis agent: Google advice: stopped at %d reads (the daily quota is shared)\n", reads)
			break
		}
		recs, n, more, err := c.recs(ctx, st, gcMaxReads-reads)
		reads += n
		if gcpHTTP(err) == 429 {
			complete = false
			fmt.Fprintln(c.log, "phrontis agent: Google advice: quota is used up")
			if c.mark != nil {
				c.mark("recommender", "quota")
			}
			break
		}
		if err != nil { // one recommender can fail (no permission, API off) while the rest work; a report with a hole is not complete
			complete = false
			fmt.Fprintf(c.log, "phrontis agent: Google advice %s: %s\n", st.spec.id, codeOf(err))
			continue
		}
		complete = complete && !more
		items = append(items, gcConvert(recs, st, c.project, ids, seen)...)
	}
	slices.SortStableFunc(items, func(a, b adviceItem) int { return cmp.Compare(b.Saving, a.Saving) })
	if len(items) > adviceMax {
		items, complete = items[:adviceMax], false
	}
	fmt.Fprintf(c.log, "phrontis agent: Google advice: %d items, %d reads\n", len(items), reads)
	return &adviceReport{Cloud: "gcp", Account: c.project, Complete: complete, Items: items}
}

// gcLocations turns the scope names of disks and addresses, and the zones of this cluster's own nodes and disks, into valid zone and region names.
// A VM always has a disk, so the zones that hold disks hold every VM. Sorted, no duplicates.
func gcLocations(disks, addrs []string, own clusterIDs) (zones, regions []string) {
	addZone := func(z string) {
		if gcLocation.MatchString(z) && !slices.Contains(zones, z) {
			zones = append(zones, z)
			if m := gcZoneReg.FindStringSubmatch(z); m != nil && !slices.Contains(regions, m[1]) {
				regions = append(regions, m[1])
			}
		}
	}
	addRegion := func(r string) {
		if gcLocation.MatchString(r) && !slices.Contains(regions, r) {
			regions = append(regions, r)
		}
	}
	for _, k := range append(slices.Clone(disks), addrs...) {
		switch {
		case strings.HasPrefix(k, "zones/"):
			addZone(trimScope(k))
		case strings.HasPrefix(k, "regions/"):
			addRegion(trimScope(k))
		}
	}
	for _, set := range []map[string]bool{own.Instances, own.Volumes} {
		for id := range set {
			if m := gcOwnZone.FindStringSubmatch(id); m != nil {
				addZone(m[1])
			} else if m := gcOwnReg.FindStringSubmatch(id); m != nil {
				addRegion(m[1])
			}
		}
	}
	slices.Sort(zones)
	slices.Sort(regions)
	return zones, regions
}

// gcNodeID turns a node's providerID (gce://project/zone/name) into the full resource name of the virtual machine, or "".
func gcNodeID(providerID string) string {
	m := gcNode.FindStringSubmatch(providerID)
	if m == nil {
		return ""
	}
	return "//compute.googleapis.com/projects/" + m[1] + "/zones/" + m[2] + "/instances/" + m[3]
}

// gcPVDisk is the full resource name of the disk of a PersistentVolume of the Persistent Disk CSI driver, or "".
func gcPVDisk(pv corev1.PersistentVolume) string {
	if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == gcPDDriver && gcPVHandle.MatchString(pv.Spec.CSI.VolumeHandle) {
		return "//compute.googleapis.com/" + pv.Spec.CSI.VolumeHandle
	}
	return ""
}
