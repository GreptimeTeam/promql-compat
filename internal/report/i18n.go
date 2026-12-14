package report

import (
	"fmt"
	"html/template"
	"strings"
)

// Lang is a report language.
type Lang string

const (
	English Lang = "en"
	Chinese Lang = "zh"
)

// ParseLangs parses a comma-separated language list such as "en,zh".
func ParseLangs(s string) ([]Lang, error) {
	var out []Lang
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		l := Lang(p)
		if l != English && l != Chinese {
			return nil, fmt.Errorf("unknown report language %q (want en or zh)", p)
		}
		out = append(out, l)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no report language in %q", s)
	}
	return out, nil
}

// FileName inserts the language before the extension of an English file
// name: REPORT.md stays REPORT.md in English and becomes REPORT.zh.md.
func (l Lang) FileName(name string) string {
	if l == English {
		return name
	}
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return name + "." + string(l)
	}
	return name[:i] + "." + string(l) + name[i:]
}

func (l Lang) htmlTag() string {
	if l == Chinese {
		return "zh-CN"
	}
	return "en"
}

// onMissing, when set, is called with every English text that has no
// translation in the requested language. Tests use it to keep the catalog
// complete.
var onMissing func(key string)

type tr struct{ lang Lang }

// T translates an English text.
func (t tr) T(key string) string {
	if t.lang == English {
		return key
	}
	if s, ok := zh[key]; ok {
		return s
	}
	if onMissing != nil {
		onMissing(key)
	}
	return key
}

// F translates an English format string and formats it. Translations
// reorder arguments with explicit indexes such as %[2]d.
func (t tr) F(key string, a ...any) string { return fmt.Sprintf(t.T(key), a...) }

// execute runs a page template with the language's text functions. The
// catalog is part of the source, so t returns trusted markup; tp formats
// arguments from report data and is escaped.
func execute(lang Lang, name string, data any) (string, error) {
	t := tr{lang}
	page, err := templates.Clone()
	if err != nil {
		return "", err
	}
	page.Funcs(template.FuncMap{
		"t":    func(key string) template.HTML { return template.HTML(t.T(key)) },
		"tp":   t.F,
		"lang": lang.htmlTag,
	})
	var b strings.Builder
	if err := page.ExecuteTemplate(&b, name, data); err != nil {
		return "", err
	}
	return b.String(), nil
}
