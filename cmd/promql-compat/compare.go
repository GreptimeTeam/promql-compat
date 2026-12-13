package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/GreptimeTeam/promql-compat/internal/report"
)

func loadReport(path string) (*report.Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r report.Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

// compareRuns prints, per suite, the in-scope cases that flipped between two
// runs and returns the number of regressions.
func compareRuns(basePath, newPath string) (int, error) {
	base, err := loadReport(basePath)
	if err != nil {
		return 0, err
	}
	cur, err := loadReport(newPath)
	if err != nil {
		return 0, err
	}
	cmp := report.Compare(base, cur)
	fmt.Printf("%s -> %s\n", base.Label, cur.Label)
	for _, d := range base.Config.Diff(cur.Config) {
		fmt.Println("  CONFIG DIFFERS", d)
	}
	for _, c := range cmp.Suites {
		fmt.Printf("  %-11s fixed %d, regressed %d, only in base %d, only in new %d, scope changed %d\n",
			c.Suite, c.Fixed, c.Regressed, c.OnlyBase, c.OnlyNew, c.ScopeChanged)
	}
	for _, c := range cmp.Regressed {
		detail := ""
		if ch := report.FirstFailure(c); ch != nil {
			detail = ch.Detail
		}
		if len(detail) > 200 {
			detail = detail[:200]
		}
		fmt.Printf("  REGRESSION %s %s %q: %s\n", c.ID, c.Status, c.Expr, detail)
	}
	return len(cmp.Regressed), nil
}

// compareHTML writes a comparison page of two or more runs, oldest first.
func loadReports(flagName string, paths []string) ([]*report.Report, error) {
	if len(paths) < 2 {
		return nil, fmt.Errorf("%s needs at least two results.json files, got %d", flagName, len(paths))
	}
	reps := make([]*report.Report, len(paths))
	for i, p := range paths {
		r, err := loadReport(p)
		if err != nil {
			return nil, err
		}
		reps[i] = r
	}
	return reps, nil
}

// compareHTML writes the comparison over runs to out, with the language
// before the extension for languages other than English.
func compareHTML(out string, paths []string, langs []report.Lang) ([]string, error) {
	reps, err := loadReports("-compare-html", paths)
	if err != nil {
		return nil, err
	}
	var written []string
	for _, l := range langs {
		page, err := report.CompareHTML(reps, l)
		if err != nil {
			return nil, err
		}
		f := l.FileName(out)
		if err := os.WriteFile(f, []byte(page), 0o644); err != nil {
			return nil, err
		}
		written = append(written, f)
	}
	return written, nil
}

// matrix writes MATRIX.md and MATRIX.html comparing runs side by side to dir.
func matrix(dir string, paths []string, langs []report.Lang) ([]string, error) {
	reps, err := loadReports("-matrix", paths)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var written []string
	for _, l := range langs {
		page, err := report.MatrixHTML(reps, l)
		if err != nil {
			return nil, err
		}
		files := map[string]string{l.FileName("MATRIX.md"): report.MatrixMarkdown(reps, l), l.FileName("MATRIX.html"): page}
		for _, name := range []string{l.FileName("MATRIX.md"), l.FileName("MATRIX.html")} {
			f := filepath.Join(dir, name)
			if err := os.WriteFile(f, []byte(files[name]), 0o644); err != nil {
				return nil, err
			}
			written = append(written, f)
		}
	}
	return written, nil
}
