package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cursopic/phrontis/internal/report"
)

func TestCheckFlags(t *testing.T) {
	defer func() { asCSV, asMD, shareIdle, topN, onlyNS, skipNS = false, false, false, 0, nil, nil }()
	for _, c := range []struct {
		json, noRecs, csv, md, share bool
		top                          int
		ns, skip                     []string
		ok                           bool
	}{
		{ok: true}, {json: true, ok: true}, {noRecs: true, ok: true}, {csv: true, ok: true},
		{csv: true, top: 3, ns: []string{"a"}, ok: true}, {md: true, top: 3, ns: []string{"a"}, ok: true},
		{json: true, csv: true}, {json: true, md: true}, {csv: true, md: true}, {top: -1},
		{json: true, top: 1}, {json: true, ns: []string{"a"}},
		{noRecs: true, top: 1}, {noRecs: true, ns: []string{"a"}}, {noRecs: true, md: true},
		{csv: true, skip: []string{"a"}, ok: true}, {ns: []string{"a"}, skip: []string{"b"}}, {json: true, skip: []string{"a"}}, {noRecs: true, skip: []string{"a"}},
		{share: true, ok: true}, {share: true, json: true, ok: true}, {share: true, csv: true}, {share: true, md: true}, {share: true, noRecs: true},
	} {
		asCSV, asMD, shareIdle, topN, onlyNS, skipNS = c.csv, c.md, c.share, c.top, c.ns, c.skip
		if err := checkFlags(c.json, c.noRecs); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

func TestTop(t *testing.T) {
	defer func() { asCSV, asMD, topN = false, false, 0 }()
	show := func(n int, csv, md bool) string {
		topN, asCSV, asMD = n, csv, md
		var out strings.Builder
		if err := output(context.Background(), &out, demoSnapshot(), report.Prices{CPUHour: 0.03}, nil, false, time.Time{}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	net := func(s string) string {
		_, s, _ = strings.Cut(s, "\nnet saving ")
		s, _, _ = strings.Cut(s, "/month")
		return s
	}
	lines := strings.SplitAfter(show(0, true, false), "\n") // header, rows, ""
	count := len(lines) - 2
	if count < 3 {
		t.Fatalf("the demo needs 3 recommendations, has %d", count)
	}
	for _, n := range []int{1, 2, count, count + 5} {
		rows := min(n, count)
		if got, want := show(n, true, false), strings.Join(lines[:rows+1], ""); got != want {
			t.Errorf("--top %d --csv:\n%s\nwant\n%s", n, got, want)
		}
		if got := strings.Count(show(n, false, true), "\n"); got != rows+2 {
			t.Errorf("--top %d --markdown: %d lines, want %d", n, got, rows+2)
		}
		all, table := show(0, false, false), show(n, false, false)
		if net(table) == "" || net(table) != net(all) {
			t.Errorf("--top %d: net saving %q, want %q", n, net(table), net(all))
		}
		if got, want := strings.Contains(table, fmt.Sprintf("%d more recommendation(s)", count-rows)), rows < count; got != want {
			t.Errorf("--top %d: says what it left out: %v, want %v", n, got, want)
		}
	}

	// Equal savings: the names decide, not the order of the pods.
	var pods []report.Pod
	for _, n := range []string{"c", "a", "b"} {
		pods = append(pods, report.Pod{Namespace: "shop", Workload: n, Node: "n1", Containers: []report.Container{{Name: "app", HasUsage: true,
			Request: report.Resources{MilliCPU: 1000}, Usage: report.Resources{MilliCPU: 100}}}})
	}
	topN = 2
	got := top(report.Build(nil, pods, report.Prices{CPUHour: 0.03}).Recs)
	if len(got) != 2 || got[0].Workload != "a" || got[1].Workload != "b" {
		t.Errorf("ties: %+v", got)
	}
}

func TestNamespaceFilter(t *testing.T) {
	for v, want := range map[string][]string{"shop": {"shop"}, "shop, kube-system": {"shop", "kube-system"}, "": nil, "shop,": nil} {
		if got, err := parseList("namespace", v); !slices.Equal(got, want) || (err == nil) != (want != nil) {
			t.Errorf("parseList(%q) = %v, %v", v, got, err)
		}
	}

	s := demoSnapshot()
	show := func(csv bool, only ...string) (string, error) {
		onlyNS, asCSV = only, csv
		defer func() { onlyNS, asCSV = nil, false }()
		var out strings.Builder
		err := output(context.Background(), &out, s, report.Prices{CPUHour: 0.03}, nil, false, time.Time{})
		return out.String(), err
	}
	var other, one string
	for _, r := range report.Build(s.nodes, s.pods, report.Prices{CPUHour: 0.03}).Recs {
		if one == "" {
			one = r.Namespace
		} else if r.Namespace != one {
			other = r.Namespace
		}
	}
	if other == "" {
		t.Fatal("the demo needs recommendations in two namespaces")
	}
	full, err := show(true)
	if err != nil || !strings.Contains(full, other+",") {
		t.Fatalf("unfiltered CSV, err %v:\n%s", err, full)
	}
	got, err := show(true, one)
	if err != nil {
		t.Fatal(err)
	}
	var want strings.Builder // the header and the namespace's own rows, figures unchanged
	for i, l := range strings.SplitAfter(full, "\n") {
		if i == 0 || strings.HasPrefix(l, one+",") {
			want.WriteString(l)
		}
	}
	if got != want.String() {
		t.Errorf("CSV of %s:\n%s\nwant\n%s", one, got, want.String())
	}
	table, err := show(false, one)
	if err != nil || strings.Contains(table, "\nSTORAGE") || strings.Contains(table, other+"/") || !strings.Contains(table, one+"/") ||
		!strings.Contains(table, "only namespaces "+one+";") {
		t.Errorf("tables of %s, err %v:\n%s", one, err, table)
	}

	skip := func(csv bool, ns ...string) (string, error) {
		skipNS = ns
		defer func() { skipNS = nil }()
		return show(csv)
	}
	got, err = skip(true, one)
	if err != nil {
		t.Fatal(err)
	}
	var rest strings.Builder // everything but the namespace's own rows
	for _, l := range strings.SplitAfter(full, "\n") {
		if !strings.HasPrefix(l, one+",") {
			rest.WriteString(l)
		}
	}
	if got != rest.String() {
		t.Errorf("CSV without %s:\n%s\nwant\n%s", one, got, rest.String())
	}
	table, err = skip(false, one)
	if err != nil || strings.Contains(table, "\nSTORAGE") || strings.Contains(table, one+"/") || !strings.Contains(table, other+"/") ||
		!strings.Contains(table, "without namespaces "+one+";") {
		t.Errorf("tables without %s, err %v:\n%s", one, err, table)
	}
	// Spec 033: the list and its counter follow the filter; payments/Deployment/worker is OOM-killed and at its CPU limit.
	// The HPA shows the snapshot's HPAs reach the list.
	s.leaks = nil // the demo snapshot carries one (spec 050); this test counts only the other risks
	s.hpas = []report.HPA{{Namespace: "checkout", Name: "web-hpa", Target: "Deployment/web", MinReplicas: 1, Replicas: 4, MaxReplicas: 4}}
	for _, c := range []struct {
		f       func(bool, ...string) (string, error)
		ns      []string
		n       int
		pay, co bool
	}{{show, nil, 3, true, true}, {show, []string{"payments"}, 2, true, false}, {skip, []string{"payments"}, 1, false, true}, {show, []string{"monitoring"}, 0, false, false}} {
		out, err := c.f(false, c.ns...)
		_, list, _ := strings.Cut(out, "\nAT RISK ")
		if err != nil || strings.HasPrefix(list, fmt.Sprintf("(%d)\n", c.n)) != (c.n > 0) || strings.Contains(list, "OOM-killed") != c.pay || strings.Contains(list, "HPA web-hpa at its maximum, 4 replicas") != c.co {
			t.Errorf("AT RISK of %v, err %v:\n%s", c.ns, err, list)
		}
	}
	s.hpas = nil
	if out, err := skip(false, "no-such"); err == nil || out != "" || !strings.Contains(err.Error(), "no-such") {
		t.Errorf("unknown excluded namespace: %q, %v", out, err)
	}
	var all []string
	for _, l := range report.Build(s.nodes, s.pods, report.Prices{}).Namespaces {
		all = append(all, l.Namespace)
	}
	if out, err := skip(false, all...); err == nil || out != "" || !strings.Contains(err.Error(), "every namespace") {
		t.Errorf("all namespaces excluded: %q, %v", out, err)
	}
	shareIdle = true
	defer func() { shareIdle = false }()
	if out, err := show(false); err != nil || !strings.Contains(out, "IDLE SHARE  WITH IDLE") || !strings.Contains(out, "\nidle     shared per node by cost;") {
		t.Errorf("--share-idle, err %v:\n%s", err, out)
	}
	shareIdle = false
	if out, err := show(false, one, "no-such"); err == nil || out != "" || !strings.Contains(err.Error(), "no-such") {
		t.Errorf("unknown namespace: %q, %v", out, err)
	}
}

func TestRunEach(t *testing.T) {
	var out, warn strings.Builder
	err := runEach(&out, &warn, []string{"dead", "prod", "stage"}, func(w io.Writer, c string) error {
		if c == "dead" {
			fmt.Fprintln(w, "half a report")
			return errors.New("no route")
		}
		fmt.Fprintln(w, "report", c)
		return nil
	})
	if err == nil || err.Error() != "1 of 3 contexts failed" {
		t.Error(err)
	}
	if want := "## prod\n\nreport prod\n\n## stage\n\nreport stage\n\n"; out.String() != want {
		t.Errorf("%q", out.String())
	}
	if want := "phrontis: context dead: no route\n"; warn.String() != want {
		t.Errorf("%q", warn.String())
	}
	if err := runEach(io.Discard, io.Discard, []string{"prod"}, func(io.Writer, string) error { return nil }); err != nil {
		t.Error(err)
	}
}
