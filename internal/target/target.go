// Package target wraps a system under test (or the reference) as a set of
// isolated datasets reachable through the Prometheus HTTP API.
package target

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/GreptimeTeam/promql-compat/internal/client"
	"github.com/GreptimeTeam/promql-compat/internal/promref"
)

type Target interface {
	Name() string
	// Endpoint addresses dataset db.
	Endpoint(db string) *client.Endpoint
	CreateDB(ctx context.Context, name string) error
	DropDB(ctx context.Context, name string) error
	// Ready makes everything written to db visible to queries.
	Ready(ctx context.Context, db string) error
}

// dbEndpoint addresses a dataset selected by the ?db= query parameter.
func dbEndpoint(base client.Endpoint, db string) *client.Endpoint {
	base.Params = url.Values{"db": {db}}
	return &base
}

func httpClient() *http.Client { return &http.Client{Timeout: 120 * time.Second} }

// Greptime is a running GreptimeDB HTTP server.
type Greptime struct {
	BaseURL    string // e.g. http://127.0.0.1:4600
	ep         client.Endpoint
	explainLog io.Writer
	explainMu  sync.Mutex
	explainErr error // first failed write to explainLog
	params     url.Values
}

func NewGreptime(baseURL string) *Greptime {
	baseURL = strings.TrimRight(baseURL, "/")
	return &Greptime{BaseURL: baseURL, ep: client.Endpoint{
		WriteURL: baseURL + "/v1/prometheus/write",
		QueryURL: baseURL + "/v1/prometheus/api/v1",
		HTTP:     httpClient(),
	}}
}

func (g *Greptime) Name() string { return "greptimedb" }
func (g *Greptime) Endpoint(db string) *client.Endpoint {
	ep := dbEndpoint(g.ep, db)
	for k, vs := range g.params {
		ep.Params[k] = append(ep.Params[k], vs...)
	}
	if g.explainLog != nil {
		ep.AfterQuery = func(ctx context.Context, q, start, end, step string) {
			g.explain(ctx, db, q, start, end, step)
		}
	}
	return ep
}

// SetParams adds URL query parameters to every remote write and query request.
func (g *Greptime) SetParams(v url.Values) { g.params = v }

// SetHeader adds a header to every query request.
func (g *Greptime) SetHeader(name, value string) {
	if g.ep.QueryHeader == nil {
		g.ep.QueryHeader = http.Header{}
	}
	g.ep.QueryHeader.Add(name, value)
}

// SetExplainLog makes every query also planned with TQL EXPLAIN on the same
// grid, with the same headers, appending one JSON line per query to w.
func (g *Greptime) SetExplainLog(w io.Writer) { g.explainLog = w }

type explainRecord struct {
	DB          string `json:"db"`
	Query       string `json:"query"`
	Start       string `json:"start"`
	End         string `json:"end"`
	Step        string `json:"step"`
	Plan        string `json:"plan,omitempty"`
	Error       string `json:"error,omitempty"`
	LegacyPlan  string `json:"legacy_plan,omitempty"`
	LegacyError string `json:"legacy_error,omitempty"`
}

func (g *Greptime) explain(ctx context.Context, db, q, start, end, step string) {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
	sql := fmt.Sprintf("TQL EXPLAIN (%s, %s, %s) %s", quote(start), quote(end), quote(step), q)
	rec := explainRecord{DB: db, Query: q, Start: start, End: end, Step: step}
	rec.Plan, rec.Error = g.explainPlan(ctx, db, sql, g.sqlHeader())
	if rec.Error != "" {
		rec.LegacyPlan, rec.LegacyError = g.explainPlan(ctx, db, sql, nil)
	}
	b, _ := json.Marshal(rec)
	g.explainMu.Lock()
	defer g.explainMu.Unlock()
	if g.explainErr == nil {
		_, g.explainErr = g.explainLog.Write(append(b, '\n'))
	}
}

// ExplainErr returns the first error writing the explain log.
func (g *Greptime) ExplainErr() error {
	g.explainMu.Lock()
	defer g.explainMu.Unlock()
	return g.explainErr
}

const (
	hintsHeader       = "X-Greptime-Hints"
	nativePromQLHint  = "query.experimental_native_promql"
	narthexQueryParam = "experimental_narthex"
)

// sqlHeader returns the query headers for /v1/sql, which takes query options
// only as hints. The PromQL API reads experimental_narthex as the native
// PromQL option, overriding a hint for it; without the same option here,
// EXPLAIN would plan with the other engine.
func (g *Greptime) sqlHeader() http.Header {
	v := g.params.Get(narthexQueryParam)
	if v == "" {
		return g.ep.QueryHeader
	}
	h := g.ep.QueryHeader.Clone()
	if h == nil {
		h = http.Header{}
	}
	var hints []string
	for _, line := range h.Values(hintsHeader) {
		for _, kv := range strings.Split(line, ",") {
			k, _, _ := strings.Cut(kv, "=")
			if kv = strings.TrimSpace(kv); kv != "" && !strings.EqualFold(strings.TrimSpace(k), nativePromQLHint) {
				hints = append(hints, kv)
			}
		}
	}
	h.Set(hintsHeader, strings.Join(append(hints, nativePromQLHint+"="+v), ", "))
	return h
}

// explainPlan returns the logical plan text, or the error message.
func (g *Greptime) explainPlan(ctx context.Context, db, sql string, header http.Header) (string, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.BaseURL+"/v1/sql?"+url.Values{"db": {db}}.Encode(),
		strings.NewReader(url.Values{"sql": {sql}}.Encode()))
	if err != nil {
		return "", err.Error()
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := g.ep.HTTP.Do(req)
	if err != nil {
		return "", err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Error  string `json:"error"`
		Output []struct {
			Records struct {
				Rows [][]any `json:"rows"`
			} `json:"records"`
		} `json:"output"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Sprintf("HTTP %s: %s", resp.Status, body)
	}
	if out.Error != "" {
		return "", out.Error
	}
	for _, o := range out.Output {
		for _, row := range o.Records.Rows {
			if len(row) == 2 && row[0] == "logical_plan" {
				s, _ := row[1].(string)
				return s, ""
			}
		}
	}
	return "", fmt.Sprintf("no logical_plan row: %s", body)
}
func (g *Greptime) Ready(context.Context, string) error { return nil }
func (g *Greptime) CreateDB(ctx context.Context, name string) error {
	return g.SQL(ctx, "CREATE DATABASE IF NOT EXISTS "+name)
}
func (g *Greptime) DropDB(ctx context.Context, name string) error {
	return g.SQL(ctx, "DROP DATABASE IF EXISTS "+name)
}

// SQL runs a statement through the HTTP SQL API.
func (g *Greptime) SQL(ctx context.Context, sql string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.BaseURL+"/v1/sql",
		strings.NewReader(url.Values{"sql": {sql}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.ep.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s: %s", sql, resp.Status, body)
	}
	return nil
}

// Version returns the server's build info as reported by the Prometheus API.
func (g *Greptime) Version(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.BaseURL+"/v1/prometheus/api/v1/status/buildinfo", nil)
	if err != nil {
		return "", err
	}
	resp, err := g.ep.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// Promref is the in-process Prometheus reference.
type Promref struct {
	S  *promref.Server
	ep client.Endpoint
}

func NewPromref(p promref.Profile) (*Promref, error) {
	s, err := promref.Start(p)
	if err != nil {
		return nil, err
	}
	return &Promref{S: s, ep: client.Endpoint{
		WriteURL:       s.WriteURL(),
		QueryURL:       s.QueryURL(),
		HTTP:           httpClient(),
		SendHistograms: true,
	}}, nil
}

func (p *Promref) Name() string                        { return "prometheus" }
func (p *Promref) Endpoint(db string) *client.Endpoint { return dbEndpoint(p.ep, db) }
func (p *Promref) Ready(context.Context, string) error { return nil }
func (p *Promref) CreateDB(_ context.Context, name string) error {
	return p.S.CreateDB(name)
}
func (p *Promref) DropDB(_ context.Context, name string) error {
	p.S.DropDB(name)
	return nil
}
