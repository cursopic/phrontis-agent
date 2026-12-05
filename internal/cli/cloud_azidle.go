package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

// Spec 048: the agent's own Azure idle checks, once a day, where Advisor is silent or late: managed disks that nothing uses and public IP
// addresses that nothing uses. The agent sends the kind, the resource id, the size or age, the region and the type (to price it).
// Never a tag, a name beyond the resource id, or any other property. Only list calls; nothing is deleted.

const (
	azIdleDiskDays = 7 // a disk younger than this may still be set up
	azIdleTime     = 3 * time.Minute
)

var (
	azDiskID = regexp.MustCompile(`^/subscriptions/` + azGUID + `/resourcegroups/[a-z0-9_][a-z0-9_.-]{0,89}/providers/microsoft\.compute/disks/[a-z0-9][a-z0-9_.-]{0,79}$`)
	azIPID   = regexp.MustCompile(`^/subscriptions/` + azGUID + `/resourcegroups/[a-z0-9_][a-z0-9_.-]{0,89}/providers/microsoft\.network/publicipaddresses/[a-z0-9][a-z0-9_.-]{0,79}$`)
	azRegion = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
	azTypeRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,24}$`)
)

// azDisk and azIP hold the few fields the checks read, as plain values; the SDK adapter fills them.
type azDisk struct {
	ID, Region, Sku string
	GiB             int
	Created         time.Time
	Unattached      bool // diskState Unattached and no managedBy
}

type azIP struct {
	ID, Region, Sku       string
	InUse                 bool   // an IP configuration, a NAT gateway or a linked address holds it
	Version, Alloc, State string // IPv4, Static, Succeeded
}

// azIdleAPI is the seam for tests.
type azIdleAPI interface {
	Disks(ctx context.Context) ([]azDisk, error)
	IPs(ctx context.Context) ([]azIP, error)
}

type azIdleChecks struct {
	api azIdleAPI
	sub string
	log io.Writer
}

func (c azIdleChecks) scan(ctx context.Context, now time.Time, own func() (clusterIDs, error)) *idleReport {
	ctx, cancel := context.WithTimeout(ctx, azIdleTime)
	defer cancel()
	ids, err := own()
	if err != nil { // a disk of this cluster's own PersistentVolumes is the cluster report's finding: without the list, skip today
		fmt.Fprintln(c.log, "phrontis agent: Azure idle checks: cannot list volumes:", err)
		return nil
	}
	rep := &idleReport{Cloud: "azure", Account: c.sub}
	for _, k := range []struct {
		kind string
		run  func(context.Context, time.Time, clusterIDs) ([]idleFinding, error)
	}{{"disk", c.disks}, {"pip", c.ips}} {
		fs, err := k.run(ctx, now, ids)
		if err != nil {
			fmt.Fprintf(c.log, "phrontis agent: Azure idle check %s: %s\n", k.kind, codeOf(err)) // the code only
			continue
		}
		whole := true
		if room := idleMax - len(rep.Findings); len(fs) > room {
			fs, whole = fs[:room], false
		}
		rep.Findings = append(rep.Findings, fs...)
		if whole {
			rep.Kinds = append(rep.Kinds, k.kind)
		}
	}
	fmt.Fprintf(c.log, "phrontis agent: Azure idle checks: %d findings\n", len(rep.Findings))
	return rep
}

// disks: a managed disk that is Unattached and has no managedBy, older than a week, that is not a PersistentVolume of this cluster and not an
// Azure Site Recovery replica (its name ends in -asrreplica).
func (c azIdleChecks) disks(ctx context.Context, now time.Time, own clusterIDs) ([]idleFinding, error) {
	ds, err := c.api.Disks(ctx)
	if err != nil {
		return nil, err
	}
	var out []idleFinding
	for _, d := range ds {
		id := strings.ToLower(d.ID)
		reg := strings.ToLower(d.Region)
		if !d.Unattached || !azDiskID.MatchString(id) || !strings.HasPrefix(id, "/subscriptions/"+c.sub+"/") || !azRegion.MatchString(reg) || own.Volumes[id] ||
			strings.HasSuffix(id, "-asrreplica") || d.Created.IsZero() || now.Sub(d.Created) < azIdleDiskDays*24*time.Hour || d.GiB < 0 {
			continue
		}
		sku := ""
		if azTypeRe.MatchString(d.Sku) {
			sku = d.Sku
		}
		out = append(out, idleFinding{Kind: "disk", ID: id, GiB: d.GiB, AgeDays: days(now, d.Created), Region: reg, Sku: sku})
	}
	return out, nil
}

// ips: an IPv4 address with a fixed allocation, Basic or Standard, that nothing holds. The fixed allocation is the one that is billed while idle.
func (c azIdleChecks) ips(ctx context.Context, _ time.Time, _ clusterIDs) ([]idleFinding, error) {
	ips, err := c.api.IPs(ctx)
	if err != nil {
		return nil, err
	}
	var out []idleFinding
	for _, p := range ips {
		id := strings.ToLower(p.ID)
		reg := strings.ToLower(p.Region)
		if p.InUse || p.Version != "IPv4" || p.Alloc != "Static" || p.State != "Succeeded" || (p.Sku != "Basic" && p.Sku != "Standard") ||
			!azIPID.MatchString(id) || !strings.HasPrefix(id, "/subscriptions/"+c.sub+"/") || !azRegion.MatchString(reg) {
			continue
		}
		out = append(out, idleFinding{Kind: "pip", ID: id, Region: reg, Sku: p.Sku})
	}
	return out, nil
}

// Disks lists the subscription's managed disks (at most azMaxPages pages) and keeps the few fields above.
func (c *azureClients) Disks(ctx context.Context) (out []azDisk, err error) {
	pg := c.disks.NewListPager(nil)
	for page := 0; pg.More(); page++ {
		if page >= azMaxPages {
			return nil, fmt.Errorf("too many pages")
		}
		r, err := pg.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range r.Value {
			if d == nil || d.Properties == nil {
				continue
			}
			x := azDisk{ID: strPtr(d.ID), Region: strPtr(d.Location), Unattached: d.Properties.DiskState != nil && string(*d.Properties.DiskState) == "Unattached" && d.ManagedBy == nil && len(d.ManagedByExtended) == 0}
			if d.SKU != nil && d.SKU.Name != nil {
				x.Sku = string(*d.SKU.Name)
			}
			if d.Properties.DiskSizeGB != nil {
				x.GiB = int(*d.Properties.DiskSizeGB)
			}
			if d.Properties.TimeCreated != nil {
				x.Created = *d.Properties.TimeCreated
			}
			out = append(out, x)
		}
	}
	return out, nil
}

// IPs lists the subscription's public IP addresses (at most azMaxPages pages).
func (c *azureClients) IPs(ctx context.Context) (out []azIP, err error) {
	pg := c.ips.NewListAllPager(nil)
	for page := 0; pg.More(); page++ {
		if page >= azMaxPages {
			return nil, fmt.Errorf("too many pages")
		}
		r, err := pg.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range r.Value {
			if p == nil || p.Properties == nil {
				continue
			}
			f := p.Properties
			x := azIP{ID: strPtr(p.ID), Region: strPtr(p.Location),
				InUse: f.IPConfiguration != nil || f.NatGateway != nil || f.LinkedPublicIPAddress != nil || f.ServicePublicIPAddress != nil}
			if f.PublicIPAddressVersion != nil {
				x.Version = string(*f.PublicIPAddressVersion)
			}
			if f.PublicIPAllocationMethod != nil {
				x.Alloc = string(*f.PublicIPAllocationMethod)
			}
			if f.ProvisioningState != nil {
				x.State = string(*f.ProvisioningState)
			}
			if p.SKU != nil && p.SKU.Name != nil {
				x.Sku = string(*p.SKU.Name)
			}
			out = append(out, x)
		}
	}
	return out, nil
}
