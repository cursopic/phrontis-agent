package report

import (
	"fmt"
	"time"
)

// Thresholds of the leak rule (spec 039). Conservative on purpose: a false "leak" costs more than a miss.
const (
	leakMinSpan   = 72 * time.Hour
	leakMinDays   = 3
	leakMinGrowth = 0.20
	leakMinBytes  = 64 << 20
	leakDrop      = 0.10 // a fall of more than this from the previous sample is a restart
)

// MemSample is the memory of one container of one pod at one time.
type MemSample struct {
	At    time.Time
	Bytes int64
	Cut   bool // a restart: this sample starts a new segment
}

// memSeries keeps one pod container's memory as one point per UTC hour: the hour's highest value. A fall of more than
// 10% from the previous raw sample opens a new point flagged Cut, so segments split as they do on the raw stream.
type memSeries struct {
	pts  []memPt
	prev int64
}

type memPt struct {
	hour  int32 // hours since the Unix epoch
	cut   bool
	bytes int64
}

func (m *memSeries) add(at time.Time, bytes int64) {
	h, cut := int32(at.Unix()/3600), m.prev > 0 && float64(bytes) < (1-leakDrop)*float64(m.prev)
	m.prev = bytes
	if n := len(m.pts); n > 0 && !cut && m.pts[n-1].hour == h {
		m.pts[n-1].bytes = max(m.pts[n-1].bytes, bytes)
		return
	}
	m.pts = append(m.pts, memPt{h, cut, bytes})
}

func (m *memSeries) samples() []MemSample {
	out := make([]MemSample, len(m.pts))
	for i, p := range m.pts {
		out[i] = MemSample{time.Unix(int64(p.hour)*3600, 0).UTC(), p.bytes, p.cut}
	}
	return out
}

// Leaked is a workload container whose memory keeps growing (spec 039).
type Leaked struct {
	Namespace, Workload, Container string
	Days                           int     // days in a row the daily peak rose
	Pct                            float64 // growth over the segment, in percent
}

// Leak applies the rule to the samples of one container of one pod, oldest first. A fall of more than 10% from the
// previous sample ends a segment. A segment of 72 h or more leaks when the UTC-day peak rises every day (3 days or
// more in a row), memory grew 20% and 64 MiB, and it is not on a plateau: the last 24 h grew at least a third of the
// mean daily growth. It returns the day count and growth of the segment that grew most.
func Leak(samples []MemSample) (days int, pct float64, ok bool) {
	start := 0
	for i := 1; i <= len(samples); i++ {
		if i < len(samples) && !samples[i].Cut && float64(samples[i].Bytes) >= (1-leakDrop)*float64(samples[i-1].Bytes) {
			continue
		}
		if d, p, y := leakSegment(samples[start:i]); y && (!ok || p > pct) {
			days, pct, ok = d, p, true
		}
		start = i
	}
	return
}

func leakSegment(s []MemSample) (days int, pct float64, ok bool) {
	if len(s) < 2 || s[len(s)-1].At.Sub(s[0].At) < leakMinSpan || s[0].Bytes <= 0 {
		return 0, 0, false
	}
	day := func(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
	var peaks []int64 // one per UTC day; a day without samples breaks the run
	for i, x := range s {
		switch {
		case i == 0:
			peaks = append(peaks, x.Bytes)
		case day(x.At).Equal(day(s[i-1].At)):
			peaks[len(peaks)-1] = max(peaks[len(peaks)-1], x.Bytes)
		case day(x.At).Equal(day(s[i-1].At).Add(24 * time.Hour)):
			peaks = append(peaks, x.Bytes)
		default:
			return 0, 0, false
		}
	}
	for i := 1; i < len(peaks); i++ {
		if peaks[i] <= peaks[i-1] {
			return 0, 0, false
		}
	}
	days = len(peaks) - 1
	grew := peaks[len(peaks)-1] - s[0].Bytes
	pct = 100 * float64(grew) / float64(s[0].Bytes)
	if days < leakMinDays || pct < 100*leakMinGrowth || grew < leakMinBytes {
		return 0, 0, false
	}
	// plateau: growth of the last 24 h against the mean daily growth of the whole segment
	end := s[len(s)-1].At
	i := 0
	for s[i].At.Before(end.Add(-24 * time.Hour)) {
		i++
	}
	lastDay := s[len(s)-1].Bytes - s[i].Bytes
	perDay := float64(grew) / (end.Sub(s[0].At).Hours() / 24)
	if float64(lastDay) < perDay/3 {
		return 0, 0, false
	}
	return days, pct, true
}

// AddLeaks adds a "leak" risk for each leaked container and flags its rec, so Explain says so. Figures stay as they are.
func AddLeaks(risks []Risk, recs []Rec, leaks []Leaked) []Risk {
	for _, l := range leaks {
		risks = append(risks, Risk{l.Namespace, l.Workload, l.Container, "leak", fmt.Sprintf("memory grew %d days in a row, +%.0f%%, suspected leak", l.Days, l.Pct)})
		for i := range recs {
			if r := &recs[i]; r.Namespace == l.Namespace && r.Workload == l.Workload && r.Container == l.Container {
				r.MemGrowing = true
			}
		}
	}
	if len(leaks) > 0 {
		sortRisks(risks)
	}
	return risks
}
