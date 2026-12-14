package corpus

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GreptimeTeam/promql-compat/internal/client"
)

func TestLoadSeriesHonoursClear(t *testing.T) {
	series, err := LoadSeries(context.Background(), `
load 1m
  before_clear 1 2 3

clear

load 1m
  after_clear 4 5 6
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 || series[0].Labels.Get("__name__") != "after_clear" {
		t.Fatalf("got %v, want only after_clear", series)
	}
}

type noDBTarget struct{}

func (noDBTarget) Name() string                           { return "nodb" }
func (noDBTarget) Endpoint(string) *client.Endpoint       { return &client.Endpoint{} }
func (noDBTarget) CreateDB(context.Context, string) error { return errors.New("port 4606 is busy") }
func (noDBTarget) DropDB(context.Context, string) error   { return nil }
func (noDBTarget) Ready(context.Context, string) error    { return nil }

// A dataset the harness cannot create says nothing about the target's
// PromQL; it must abort the run, not fail the file's evals.
func TestRunFileAbortsWhenDatabaseCannotBeCreated(t *testing.T) {
	r := &Runner{Target: noDBTarget{}, RunID: "t"}
	cases, err := r.RunFile(context.Background(), "x.test", `
load 1m
  m 1 2 3

eval instant at 1m m
  m 2
`)
	if err == nil || !strings.Contains(err.Error(), "port 4606 is busy") {
		t.Fatalf("err = %v, cases = %d; want the create error", err, len(cases))
	}
}
