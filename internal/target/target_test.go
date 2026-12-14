package target

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The PromQL API lets experimental_narthex override a native PromQL hint;
// EXPLAIN must ask /v1/sql for the same engine, or the log shows the plan of
// an engine the measured query did not use.
func TestExplainRequestsTheMeasuredEngine(t *testing.T) {
	for _, tc := range []struct {
		name, params, hints, want string
	}{
		{"hint only", "", "query.experimental_native_promql=true", "query.experimental_native_promql=true"},
		{"param only", "experimental_narthex=true", "", "query.experimental_native_promql=true"},
		{"param overrides hint", "experimental_narthex=false", "query.experimental_native_promql=true, query.parallelism=2",
			"query.parallelism=2, query.experimental_native_promql=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("X-Greptime-Hints")
				_, _ = io.WriteString(w, `{"output":[{"records":{"rows":[["logical_plan","plan"]]}}]}`)
			}))
			defer srv.Close()
			g := NewGreptime(srv.URL)
			v, _ := url.ParseQuery(tc.params)
			g.SetParams(v)
			if tc.hints != "" {
				g.SetHeader("x-greptime-hints", tc.hints)
			}
			g.SetExplainLog(io.Discard)
			g.explain(context.Background(), "db", "up", "0", "60", "15")
			if got != tc.want {
				t.Fatalf("x-greptime-hints = %q, want %q", got, tc.want)
			}
		})
	}
}
