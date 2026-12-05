package report

import (
	"cmp"
	"slices"
	"time"
)

// Volume is one PersistentVolume. Namespace and Claim are set only while it is Bound to a claim.
// Type is the EBS volume type, or "" when it is not an EBS CSI volume or its StorageClass is gone.
type Volume struct {
	Name, Namespace, Claim string
	Bytes                  int64
	Type                   string
	Class                  string    // StorageClass name; "" for older agents
	Created                time.Time // when the PV was created; zero for older agents (Kubernetes keeps no "unbound since")
}

// UnboundVolume is one unclaimed PV for the steps panel. Monthly is 0 when the type has no price (the line's Unpriced counts it).
type UnboundVolume struct {
	Name, Class string
	GiB         float64
	Created     time.Time
	Monthly     float64
}

// Gp3Volume is one gp2 PV that a StorageClass change to gp3 would make cheaper. Monthly is the gp2 price, NewMonthly the gp3 price of the same GiB.
// CheckIOPS marks a volume over Gp2IOPSFloorGiB: its gp2 baseline is above gp3's 3000 IOPS, so matching it on gp3 costs extra and no saving is claimed.
type Gp3Volume struct {
	Name, Class         string
	GiB                 float64
	Monthly, NewMonthly float64
	CheckIOPS           bool
}

// Gp2IOPSFloorGiB is the size above which gp2 gives more than 3000 IOPS (3 per GiB), the gp3 baseline.
const Gp2IOPSFloorGiB = 1000

// StorageLine is one row of storage: a namespace's claimed volumes, or the unclaimed ones (Namespace "").
// Unpriced counts the volumes whose type has no price; their GiB are counted but add nothing to Monthly.
type StorageLine struct {
	Namespace string
	Volumes   int
	GiB       float64
	Monthly   float64
	Unpriced  int
}

// Storage is billed per provisioned GiB, separate from compute (it never enters Report.Monthly or IdleMonthly).
// Unclaimed holds PVs with no claim (Available, Released): provisioned and billed, used by nobody.
type Storage struct {
	Namespaces []StorageLine
	Unclaimed  StorageLine
	Unbound    []UnboundVolume `json:",omitempty"` // each unclaimed PV, dearest first; absent in older exports
	Gp3        []Gp3Volume     `json:",omitempty"` // each gp2 PV with both prices known and gp3 cheaper, dearest first; absent in older exports
	Total      StorageLine
}

// BuildStorage prices volumes at perGiBMonth[type]; a missing type leaves the volume unpriced.
func BuildStorage(vols []Volume, perGiBMonth map[string]float64) Storage {
	var s Storage
	by := map[string]*StorageLine{}
	for _, v := range vols {
		l := &s.Unclaimed
		if v.Namespace != "" {
			if by[v.Namespace] == nil {
				by[v.Namespace] = &StorageLine{Namespace: v.Namespace}
			}
			l = by[v.Namespace]
		}
		gib := float64(v.Bytes) / (1 << 30)
		price, ok := perGiBMonth[v.Type]
		if v.Namespace == "" {
			s.Unbound = append(s.Unbound, UnboundVolume{v.Name, v.Class, gib, v.Created, gib * price})
		}
		if g3, ok3 := perGiBMonth["gp3"]; v.Type == "gp2" && v.Namespace != "" && ok && ok3 && g3 < price {
			s.Gp3 = append(s.Gp3, Gp3Volume{v.Name, v.Class, gib, gib * price, gib * g3, gib > Gp2IOPSFloorGiB})
		}
		for _, x := range []*StorageLine{l, &s.Total} {
			x.Volumes++
			x.GiB += gib
			if ok {
				x.Monthly += gib * price
			} else {
				x.Unpriced++
			}
		}
	}
	slices.SortFunc(s.Unbound, func(a, b UnboundVolume) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(b.GiB, a.GiB), cmp.Compare(a.Name, b.Name))
	})
	slices.SortFunc(s.Gp3, func(a, b Gp3Volume) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(a.Name, b.Name))
	})
	for _, l := range by {
		s.Namespaces = append(s.Namespaces, *l)
	}
	slices.SortFunc(s.Namespaces, func(a, b StorageLine) int {
		return cmp.Or(cmp.Compare(b.Monthly, a.Monthly), cmp.Compare(b.GiB, a.GiB), cmp.Compare(a.Namespace, b.Namespace))
	})
	return s
}

// Gp3Saving is the monthly saving of the gp3 change and the volumes it counts; CheckIOPS volumes add nothing.
func (s Storage) Gp3Saving() (n int, saving float64) {
	for _, v := range s.Gp3 {
		if !v.CheckIOPS {
			n++
			saving += v.Monthly - v.NewMonthly
		}
	}
	return
}
