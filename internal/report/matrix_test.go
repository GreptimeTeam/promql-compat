package report

import (
	"slices"
	"strings"
	"testing"

	"github.com/GreptimeTeam/promql-compat/internal/result"
)

// The threshold for a shared failure: two failures at least, and at least
// half of the runs that have the case in scope.
func TestSharedFailures(t *testing.T) {
	run := func(cases ...result.Case) *Report { return &Report{Cases: cases} }
	reps := []*Report{
		run(caseOf("1", "a", result.FailValue), caseOf("2", "b", result.FailValue), caseOf("3", "c", result.FailValue), caseOf("4", "d", result.FailValue)),
		run(caseOf("1", "a", result.FailValue), caseOf("2", "b", result.FailValue), caseOf("3", "c", result.Pass), caseOf("4", "d", result.FailValue, result.TagExperimental)),
		run(caseOf("1", "a", result.FailError), caseOf("2", "b", result.Pass), caseOf("3", "c", result.Pass)),
		run(caseOf("1", "a", result.Pass), caseOf("2", "b", result.Pass), caseOf("3", "c", result.Pass), caseOf("4", "d", result.Pass)),
	}
	got, total := sharedFailures(reps, []string{"r1", "r2", "r3", "r4"})
	// a: 3 of 4; b: 2 of 4; c: 1 of 4; d: in scope in r1 and r4 only, 1 failure.
	if total != 2 || got[0].Expr != "a" || got[1].Expr != "b" {
		t.Fatalf("got %+v (total %d), want a then b", got, total)
	}
	if !slices.Equal(got[0].Failing, []string{"r1", "r2", "r3"}) || got[0].InScope != 4 {
		t.Fatalf("a: %+v", got[0])
	}
}

// Every text a report shows must have a Chinese translation; otherwise the
// Chinese report silently mixes in English. The fixtures reach the
// conditional sections: failures and none, missing suites, configuration
// differences, regressions and fixes.
func TestChineseCatalogIsComplete(t *testing.T) {
	var missing []string
	onMissing = func(k string) {
		if !slices.Contains(missing, k) {
			missing = append(missing, k)
		}
	}
	defer func() { onMissing = nil }()

	expr := `label_replace(up, "a", "<script>", "", "")`
	corpus := caseOf("c1", "rate(up[1m])", result.Pass)
	corpus.Suite = "corpus"
	excluded := caseOf("c2", "up", result.FailValue, result.TagExperimental)
	excluded.Suite = "corpus"
	a := &Report{Target: "greptimedb", Label: "a", Config: Config{FuzzSeed: 1}, Cases: []result.Case{corpus, excluded, caseOf("1", expr, result.FailValue), caseOf("2", "sum(up)", result.Pass)}}
	b := &Report{Target: "mimir", Label: "b", Config: Config{FuzzSeed: 2}, Cases: []result.Case{caseOf("1", expr, result.FailValue), caseOf("2", "sum(up)", result.FailValue)}}
	c := &Report{Target: "thanos", Label: "c", Cases: []result.Case{caseOf("1", expr, result.Pass), caseOf("2", "sum(up)", result.Pass)}}
	other := &Report{Target: "openobserve", Label: "d", Cases: []result.Case{corpus}}

	var pages []string // HTML only; Markdown keeps queries verbatim
	for _, rep := range []*Report{a, c} {
		_ = rep.Markdown(Chinese)
		page, err := rep.HTML(Chinese)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, page)
	}
	for _, reps := range [][]*Report{{a, b, c}, {c, a}} {
		page, err := CompareHTML(reps, Chinese)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, page)
	}
	for _, reps := range [][]*Report{{a, b, c}, {b, other}} {
		page, err := MatrixHTML(reps, Chinese)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, page)
		_ = MatrixMarkdown(reps, Chinese)
	}
	if len(missing) > 0 {
		t.Fatalf("no Chinese translation for:\n%s", strings.Join(missing, "\n"))
	}
	for _, p := range pages {
		if strings.Contains(p, "<script>\"") {
			t.Fatal("query text is not escaped")
		}
	}
}

// Construct rates compare runs; a case only some runs have in scope (another
// fuzz seed, a nondeterministic exclusion) must not count for any run.
func TestConstructRatesUseCommonCases(t *testing.T) {
	a := &Report{Cases: []result.Case{
		caseOf("1", "rate(a[1m])", result.FailValue),
		caseOf("2", "rate(b[1m])", result.Pass),
		caseOf("3", "rate(c[1m])", result.Pass),
	}}
	b := &Report{Cases: []result.Case{
		caseOf("1", "rate(a[1m])", result.Pass),
		caseOf("3", "rate(c[1m])", result.FailValue, result.TagNondeterministic),
		caseOf("4", "rate(d[1m])", result.FailValue),
	}}
	d := matrixOf([]*Report{a, b})
	if d.CommonCases != 1 || len(d.AllCons) == 0 {
		t.Fatalf("common cases %d, constructs %+v; want 1 case", d.CommonCases, d.AllCons)
	}
	for _, c := range d.AllCons {
		if c.Cells[0].Total != 1 || c.Cells[1].Total != 1 {
			t.Fatalf("%s: %+v, want one case per run", c.Name, c.Cells)
		}
	}
}

// A regex alternation inside a query or signature must not split a Markdown
// table cell, and the query must stay in its code span.
func TestMarkdownTablesKeepTheirColumns(t *testing.T) {
	expr := `rate(m{method=~"GET|POST"}[1m])`
	a := &Report{Target: "a", Cases: []result.Case{caseOf("1", expr, result.FailValue)}}
	b := &Report{Target: "b", Cases: []result.Case{caseOf("1", expr, result.FailValue)}}
	for name, md := range map[string]string{"REPORT.md": a.Markdown(English), "MATRIX.md": MatrixMarkdown([]*Report{a, b}, English)} {
		if !strings.Contains(md, "`"+`rate(m{method=~"GET\|POST"}[1m])`+"`") {
			t.Fatalf("%s: query missing from tables or not in a code span", name)
		}
		cols := -1
		for i, line := range strings.Split(md, "\n") {
			if !strings.HasPrefix(line, "|") {
				cols = -1
				continue
			}
			n := strings.Count(line, "|") - strings.Count(line, `\|`)
			if cols < 0 {
				cols = n
			} else if n != cols {
				t.Fatalf("%s line %d has %d separators, header has %d: %s", name, i+1, n, cols, line)
			}
		}
	}
}
