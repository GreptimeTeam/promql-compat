package report

import (
	"fmt"
	"sort"
	"strings"

	"github.com/GreptimeTeam/promql-compat/internal/result"
)

const (
	matrixConstructMinCases = 10
	matrixConstructLimit    = 25
	matrixSharedLimit       = 30
	matrixSignatureLimit    = 10
)

type matrixRun struct {
	runInfo
	Command    string
	ConfigDiff []string // against the first run, suites left out
}

// matrixCell is one run's result in one suite. Name is the run name, so the
// outcome-bar template applies as it does to a suite row.
type matrixCell struct {
	Name               string
	Present            bool
	Strict, ValuesOnly Rate
	NameOnly, Other    int
	Excluded           int
}

type matrixSuite struct {
	Suite string
	Cells []matrixCell
}

type matrixConstruct struct {
	Name  string
	Cells []coverageCell // per run, over the cases every run has in scope
	min   float64
}

type matrixShared struct {
	Suite, Group, Expr string
	Failing            []string
	InScope            int
}

type matrixSuiteDetail struct {
	Suite      string
	Causes     []causeCount
	Signatures []signature
}

type matrixDetail struct {
	Name   string
	Suites []matrixSuiteDetail
}

type matrixData struct {
	Runs         []matrixRun
	Suites       []matrixSuite
	CommonSuites []string
	CommonCases  int               // cases every run has in scope in CommonSuites
	Constructs   []matrixConstruct // lowest pass rates, at most matrixConstructLimit
	AllCons      []matrixConstruct
	Shared       []matrixShared
	SharedTotal  int
	Details      []matrixDetail
}

// matrixOf compares runs of different targets side by side. Unlike the
// comparison over versions it has no order: no deltas, no fixed or regressed
// cases.
func matrixOf(reps []*Report) matrixData {
	var d matrixData
	var suites []string
	seen := map[string]bool{}
	byRun := make([]map[string][]result.Case, len(reps))
	for i, rep := range reps {
		names, m := rep.bySuite()
		byRun[i] = m
		for _, n := range names {
			if !seen[n] {
				seen[n] = true
				suites = append(suites, n)
			}
		}
		r := matrixRun{runInfo: runInfoOf(rep), Command: oneLine(strings.Join(rep.Config.Args, " "))}
		for _, diff := range reps[0].Config.Diff(rep.Config) {
			if !strings.HasPrefix(diff, "suites:") {
				r.ConfigDiff = append(r.ConfigDiff, diff)
			}
		}
		d.Runs = append(d.Runs, r)
	}
	names := make([]string, len(d.Runs))
	for i, r := range d.Runs {
		names[i] = r.Name
	}

	for _, s := range suites {
		ms := matrixSuite{Suite: s}
		for i := range reps {
			cell := matrixCell{Name: names[i]}
			if cases := byRun[i][s]; len(cases) > 0 {
				v := views(cases)
				cell.Present = true
				cell.Strict, cell.ValuesOnly = v[0], v[3]
				cell.NameOnly = v[3].Passed - v[0].Passed
				cell.Other = v[3].Total - v[3].Passed
				cell.Excluded = rateOf(cases).Excluded
			}
			ms.Cells = append(ms.Cells, cell)
		}
		d.Suites = append(d.Suites, ms)
	}

	for _, s := range suites {
		common := true
		for i := range reps {
			if len(byRun[i][s]) == 0 {
				common = false
			}
		}
		if common {
			d.CommonSuites = append(d.CommonSuites, s)
		}
	}
	common, n := commonCases(byRun, d.CommonSuites)
	d.CommonCases = n
	d.AllCons, d.Constructs = matrixConstructs(common, d.CommonSuites)

	d.Shared, d.SharedTotal = sharedFailures(reps, names)

	for i := range reps {
		md := matrixDetail{Name: names[i]}
		for _, s := range suites {
			cases := byRun[i][s]
			if len(cases) == 0 {
				continue
			}
			md.Suites = append(md.Suites, matrixSuiteDetail{Suite: s, Causes: causeCounts(cases), Signatures: signatures(cases, matrixSignatureLimit)})
		}
		d.Details = append(d.Details, md)
	}
	return d
}

// commonCases keeps, per run, the cases of suites that every run has in
// scope, matched by suite, ID and expression, and returns their number. Fuzz
// seeds, corpus file filters and nondeterministic exclusions can differ
// between runs; without this a construct's rates would cover different
// queries.
func commonCases(byRun []map[string][]result.Case, suites []string) ([]map[string][]result.Case, int) {
	type key struct{ suite, id, expr string }
	runs := map[key]int{}
	for _, m := range byRun {
		seen := map[key]bool{}
		for _, s := range suites {
			for _, c := range m[s] {
				if k := (key{c.Suite, c.ID, c.Expr}); !c.Excluded() && !seen[k] {
					seen[k] = true
					runs[k]++
				}
			}
		}
	}
	n := 0
	for _, r := range runs {
		if r == len(byRun) {
			n++
		}
	}
	out := make([]map[string][]result.Case, len(byRun))
	for i, m := range byRun {
		out[i] = map[string][]result.Case{}
		for _, s := range suites {
			for _, c := range m[s] {
				if !c.Excluded() && runs[key{c.Suite, c.ID, c.Expr}] == len(byRun) {
					out[i][s] = append(out[i][s], c)
				}
			}
		}
	}
	return out, n
}

// matrixConstructs sums each construct over the common cases. all has every
// construct some run uses; lowest has those with enough cases in every run
// and a failure in some, lowest minimum pass rate first.
func matrixConstructs(byRun []map[string][]result.Case, common []string) (all, lowest []matrixConstruct) {
	if len(common) == 0 {
		return nil, nil
	}
	cells := map[string][]coverageCell{}
	for i, m := range byRun {
		for _, row := range coverageTable(common, m) {
			if cells[row.Construct] == nil {
				cells[row.Construct] = make([]coverageCell, len(byRun))
			}
			for _, c := range row.Cells {
				if c != nil {
					cells[row.Construct][i].Total += c.Total
					cells[row.Construct][i].Passed += c.Passed
					cells[row.Construct][i].Data += c.Data
				}
			}
		}
	}
	for name, cs := range cells {
		mc := matrixConstruct{Name: name, Cells: cs, min: 101}
		used, comparable, failing := false, true, false
		for _, c := range cs {
			used = used || c.Total > 0
			comparable = comparable && c.Total >= matrixConstructMinCases
			failing = failing || c.Passed < c.Total
			if c.Total > 0 {
				mc.min = min(mc.min, 100*float64(c.Passed)/float64(c.Total))
			}
		}
		if !used {
			continue
		}
		all = append(all, mc)
		if comparable && failing {
			lowest = append(lowest, mc)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	sort.Slice(lowest, func(i, j int) bool {
		if lowest[i].min != lowest[j].min {
			return lowest[i].min < lowest[j].min
		}
		return lowest[i].Name < lowest[j].Name
	})
	if len(lowest) > matrixConstructLimit {
		lowest = lowest[:matrixConstructLimit]
	}
	return all, lowest
}

// sharedFailures lists the cases, matched by suite, ID and expression, that
// fail in at least two runs and in at least half of the runs that have them
// in scope.
func sharedFailures(reps []*Report, names []string) ([]matrixShared, int) {
	type key struct{ suite, id, expr string }
	type entry struct {
		matrixShared
		order int
	}
	m := map[key]*entry{}
	n := 0
	for i, rep := range reps {
		for j := range rep.Cases {
			c := &rep.Cases[j]
			if c.Excluded() {
				continue
			}
			k := key{c.Suite, c.ID, c.Expr}
			e := m[k]
			if e == nil {
				e = &entry{matrixShared: matrixShared{Suite: c.Suite, Group: c.Group, Expr: c.Expr}, order: n}
				n++
				m[k] = e
			}
			e.InScope++
			if !c.Status.Passed() {
				e.Failing = append(e.Failing, names[i])
			}
		}
	}
	var out []entry
	for _, e := range m {
		if f := len(e.Failing); f >= 2 && 2*f >= e.InScope {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Failing) != len(out[j].Failing) {
			return len(out[i].Failing) > len(out[j].Failing)
		}
		return out[i].order < out[j].order
	})
	total := len(out)
	if len(out) > matrixSharedLimit {
		out = out[:matrixSharedLimit]
	}
	shared := make([]matrixShared, len(out))
	for i, e := range out {
		shared[i] = e.matrixShared
	}
	return shared, total
}

// MatrixHTML renders the side-by-side comparison of runs as one page.
func MatrixHTML(reps []*Report, lang Lang) (string, error) {
	return execute(lang, "matrix.html", matrixOf(reps))
}

// MatrixMarkdown renders the side-by-side comparison of runs in Markdown,
// with every construct instead of the lowest ones only.
func MatrixMarkdown(reps []*Report, lang Lang) string {
	t := tr{lang}
	d := matrixOf(reps)
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	row := func(cells ...string) {
		for i, c := range cells {
			cells[i] = tableCell(c)
		}
		w("| %s |\n", strings.Join(cells, " | "))
	}
	sep := func(n int) { w("|%s\n", strings.Repeat("---|", n)) }

	w("# %s\n\n", t.T("PromQL compatibility matrix"))
	row(t.T("Run"), t.T("Target"), t.T("Build"), t.T("Harness"), t.T("Started"), t.T("Command"))
	sep(6)
	for _, r := range d.Runs {
		row(r.Name, r.Target, r.Build, t.orUnknown(r.Harness), r.Started, "`"+r.Command+"`")
	}
	w("\n")
	for _, r := range d.Runs {
		if len(r.ConfigDiff) > 0 {
			w("> %s %s\n\n", t.F("%s ran with a different configuration from %s:", r.Name, d.Runs[0].Name), strings.Join(r.ConfigDiff, "; "))
		}
	}

	w("## %s\n\n%s\n\n", t.T("Compatibility rate"), t.T(passRule+" "+exclusionRule))
	header := append([]string{t.T("Run")}, suiteNames(d.Suites)...)
	for _, view := range []struct {
		title string
		cell  func(matrixCell) string
	}{
		{t.T("Strict"), func(c matrixCell) string { return c.Strict.String() }},
		{t.T("Ignoring `__name__`"), func(c matrixCell) string { return c.ValuesOnly.String() }},
		{t.T("Excluded"), func(c matrixCell) string { return fmt.Sprint(c.Excluded) }},
	} {
		w("### %s\n\n", view.title)
		row(header...)
		sep(len(header))
		for i, r := range d.Runs {
			cells := []string{r.Name}
			for _, s := range d.Suites {
				if c := s.Cells[i]; c.Present {
					cells = append(cells, view.cell(c))
				} else {
					cells = append(cells, t.T("not run"))
				}
			}
			row(cells...)
		}
		w("\n")
	}

	w("## %s\n\n", t.T("Pass rate by construct"))
	if len(d.CommonSuites) == 0 {
		w("%s\n\n", t.T("The runs have no suite in common."))
	} else {
		w("%s\n\n", t.F("Cases using each function, aggregation or operator, as *passed/total*, over the %[1]d cases every run has in scope in %[2]s.", d.CommonCases, strings.Join(d.CommonSuites, ", ")))
		row(append([]string{t.T("Construct")}, runNames(d.Runs)...)...)
		sep(len(d.Runs) + 1)
		for _, c := range d.AllCons {
			cells := []string{c.Name}
			for _, cc := range c.Cells {
				if cc.Total == 0 {
					cells = append(cells, "0")
				} else {
					cells = append(cells, fmt.Sprintf("%d/%d", cc.Passed, cc.Total))
				}
			}
			row(cells...)
		}
		w("\n")
	}

	w("## %s\n\n%s\n\n", t.T("Failures shared across runs"), t.T(sharedRule))
	if len(d.Shared) == 0 {
		w("%s\n\n", t.T("None."))
	} else {
		if d.SharedTotal > len(d.Shared) {
			w("%s\n\n", t.F("The first %d of %d such cases.", len(d.Shared), d.SharedTotal))
		}
		row(t.T("Suite"), t.T("Group"), t.T("Query"), t.T("Failing in"))
		sep(4)
		for _, s := range d.Shared {
			row(s.Suite, s.Group, "`"+oneLine(truncate(s.Expr, 160))+"`", t.F("%d of %d: %s", len(s.Failing), s.InScope, strings.Join(s.Failing, ", ")))
		}
		w("\n")
	}

	for _, det := range d.Details {
		w("## %s\n\n", det.Name)
		for _, s := range det.Suites {
			w("### %s `%s`\n\n", t.T("Suite"), s.Suite)
			if len(s.Causes) == 0 {
				w("%s\n\n", t.T("No in-scope failures."))
				continue
			}
			row(t.T("Cause"), t.T("Cases involved"), t.T("Sole cause"))
			sep(3)
			for _, cc := range s.Causes {
				row(cc.Cause, fmt.Sprint(cc.Involved), fmt.Sprint(cc.Sole))
			}
			w("\n")
			if len(s.Signatures) > 0 {
				row(t.T("Checks"), t.T("Signature"), t.T("Example"))
				sep(3)
				for _, sg := range s.Signatures {
					row(fmt.Sprint(sg.N), oneLine(sg.Sig), "`"+oneLine(truncate(sg.Query, 120))+"` @ "+sg.Time)
				}
				w("\n")
			}
		}
	}
	w("%s\n", t.T("Each run's `REPORT.md` lists every failure of that run."))
	return b.String()
}

const sharedRule = "Cases, matched by suite, ID and expression, that fail in at least two runs and in at least half of the runs that have them in scope. Runs of the same database count separately."

func suiteNames(ss []matrixSuite) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = s.Suite
	}
	return out
}

func runNames(rs []matrixRun) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = r.Name
	}
	return out
}

// FailShare is the share of failed cases in percent, for heat map cells.
func (c coverageCell) FailShare() float64 {
	if c.Total == 0 {
		return 0
	}
	return 100 * float64(c.Total-c.Passed) / float64(c.Total)
}
