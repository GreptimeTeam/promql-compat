package report

import (
	"slices"
	"strings"
	"testing"

	"github.com/GreptimeTeam/promql-compat/internal/result"
)

// A case failing on most targets is reported as a likely reference or
// harness problem, so the threshold decides what readers stop blaming the
// targets for: two failures at least, and at least half of the runs that
// have the case in scope.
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
