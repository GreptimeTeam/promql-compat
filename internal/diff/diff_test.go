package diff

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"

	"github.com/GreptimeTeam/promql-compat/internal/client"
	"github.com/GreptimeTeam/promql-compat/internal/datagen"
	"github.com/GreptimeTeam/promql-compat/internal/promref"
	"github.com/GreptimeTeam/promql-compat/internal/target"
)

type deadTarget struct{ ep *client.Endpoint }

func (d deadTarget) Name() string                           { return "dead" }
func (d deadTarget) Endpoint(string) *client.Endpoint       { return d.ep }
func (d deadTarget) Ready(context.Context, string) error    { return nil }
func (d deadTarget) CreateDB(context.Context, string) error { return nil }
func (d deadTarget) DropDB(context.Context, string) error   { return nil }

// A failed second reference request is not evidence of nondeterminism; it
// must not exclude the case and hide the target's wrong answer.
func TestRecheckFailureIsNotNondeterministic(t *testing.T) {
	ctx := context.Background()
	newRef := func(v float64) *target.Promref {
		p, err := target.NewPromref(promref.ProfileServer)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.S.Close)
		if err := p.CreateDB(ctx, "db"); err != nil {
			t.Fatal(err)
		}
		s := client.Series{Labels: labels.FromStrings("__name__", "m"), Floats: []promql.FPoint{{T: 0, F: v}}}
		if err := p.Endpoint("db").Write(ctx, []client.Series{s}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	dead := deadTarget{&client.Endpoint{QueryURL: "http://127.0.0.1:1/api/v1", HTTP: &http.Client{Timeout: time.Second}}}
	r := &Runner{Ref: newRef(1), Target: newRef(2), Ref2: dead}
	ch := r.Check(ctx, "db", "m", Query{Start: time.Unix(0, 0)})
	if ch.Nondeterministic || ch.Status.Passed() {
		t.Fatalf("got status %s, nondeterministic %v", ch.Status, ch.Nondeterministic)
	}
}

// Which of several tied series topk and bottomk return depends on the order
// the engine reads them in, so a target with another order is not wrong.
func TestTiesAreNondeterministic(t *testing.T) {
	ctx := context.Background()
	var refs []*target.Promref
	for range 3 {
		p, err := target.NewPromref(promref.ProfileServer)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.S.Close)
		refs = append(refs, p)
	}
	ds := &datagen.Dataset{}
	for i, v := range []float64{5, 1, 1, 1, 0} {
		ds.Series = append(ds.Series, client.Series{
			Labels: labels.FromStrings("__name__", "m", "i", strconv.Itoa(i)),
			Floats: []promql.FPoint{{T: 0, F: v}},
		})
	}
	r := &Runner{Ref: refs[0], Target: refs[1], Ref2: refs[2]}
	if err := r.Load(ctx, "db", ds); err != nil {
		t.Fatal(err)
	}
	for expr, want := range map[string]bool{
		"topk(2, m)":    true,
		"bottomk(2, m)": true,
		"topk(1, m)":    false,
		"topk(4, m)":    false,
		"sum(m)":        false,
	} {
		if ch := r.Check(ctx, "db", expr, Query{Start: time.Unix(0, 0)}); ch.Nondeterministic != want {
			t.Errorf("%s: nondeterministic %v, want %v (%s)", expr, ch.Nondeterministic, want, ch.Detail)
		}
	}
}
