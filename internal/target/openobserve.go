package target

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/promql"

	"github.com/GreptimeTeam/promql-compat/internal/client"
)

const (
	openobserveUser     = "root@example.com"
	openobservePassword = "Complexpass#123"
)

// OpenObserveEnv is the configuration the harness sets besides addresses,
// data directory and credentials. PromQL reads unflushed samples only for
// recent time windows, so the past datasets become queryable when their files
// move to storage: one second after the write instead of ten minutes. Range
// query results are cached by default, and metric names are lowercased.
var OpenObserveEnv = []string{
	"ZO_MAX_FILE_RETENTION_TIME=1",
	"ZO_FILE_PUSH_INTERVAL=1",
	"ZO_MEM_PERSIST_INTERVAL=1",
	"ZO_RESULT_CACHE_ENABLED=false",
	"ZO_FORMAT_STREAM_NAME_TO_LOWERCASE=false",
	"ZO_TELEMETRY=false",
	"ZO_USAGE_REPORTING_ENABLED=false",
}

// LaunchOpenObserve starts an OpenObserve single node on port (HTTP) and
// port+1 (gRPC) with a private data directory.
func LaunchOpenObserve(ctx context.Context, bin string, port int, workDir string, keepData bool) (*Process, error) {
	return launch(ctx, "openobserve", workDir, []int{port, port + 1}, "/healthz", keepData, func(dataDir string) *exec.Cmd {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(),
			"ZO_DATA_DIR="+dataDir+"/",
			"ZO_HTTP_ADDR=127.0.0.1",
			fmt.Sprintf("ZO_HTTP_PORT=%d", port),
			"ZO_GRPC_ADDR=127.0.0.1",
			fmt.Sprintf("ZO_GRPC_PORT=%d", port+1),
			"ZO_ROOT_USER_EMAIL="+openobserveUser,
			"ZO_ROOT_USER_PASSWORD="+openobservePassword,
		)
		cmd.Env = append(cmd.Env, OpenObserveEnv...)
		return cmd
	})
}

// OpenObserve isolates datasets as organizations, which the first write
// creates. The open-source build cannot delete an organization; the data
// directory belongs to this run.
type OpenObserve struct {
	BaseURL string
	hc      *http.Client
	auth    http.Header

	mu      sync.Mutex
	written map[string]map[string]*o2Metric // db -> metric name
}

type o2Metric struct {
	series     map[string]bool
	minT, maxT int64
}

func NewOpenObserve(baseURL string) *OpenObserve {
	auth := http.Header{}
	auth.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(openobserveUser+":"+openobservePassword)))
	return &OpenObserve{BaseURL: strings.TrimRight(baseURL, "/"), hc: httpClient(), auth: auth, written: map[string]map[string]*o2Metric{}}
}

func (o *OpenObserve) Name() string { return "openobserve" }

func (o *OpenObserve) Endpoint(db string) *client.Endpoint {
	base := o.BaseURL + "/api/" + db + "/prometheus/api/v1"
	return &client.Endpoint{
		WriteURL:   base + "/write",
		QueryURL:   base,
		HTTP:       o.hc,
		Header:     o.auth,
		AfterWrite: func(ts []prompb.TimeSeries) { o.wrote(db, ts) },
	}
}

// wrote records, per metric, the series with a non-NaN sample and their time
// span: NaN samples, stale markers included, are not stored.
func (o *OpenObserve) wrote(db string, ts []prompb.TimeSeries) {
	o.mu.Lock()
	defer o.mu.Unlock()
	ms := o.written[db]
	if ms == nil {
		ms = map[string]*o2Metric{}
		o.written[db] = ms
	}
	for _, x := range ts {
		var lb labels.ScratchBuilder
		name := ""
		for _, l := range x.Labels {
			lb.Add(l.Name, l.Value)
			if l.Name == labels.MetricName {
				name = l.Value
			}
		}
		key := lb.Labels().String()
		for _, s := range x.Samples {
			if math.IsNaN(s.Value) {
				continue
			}
			m := ms[name]
			if m == nil {
				m = &o2Metric{series: map[string]bool{}, minT: s.Timestamp, maxT: s.Timestamp}
				ms[name] = m
			}
			m.series[key] = true
			m.minT, m.maxT = min(m.minT, s.Timestamp), max(m.maxT, s.Timestamp)
		}
	}
}

func (o *OpenObserve) CreateDB(context.Context, string) error { return nil }
func (o *OpenObserve) DropDB(context.Context, string) error   { return nil }

// Ready waits until every written series of every metric is visible to PromQL.
func (o *OpenObserve) Ready(ctx context.Context, db string) error {
	o.mu.Lock()
	type check struct {
		q    string
		at   time.Time
		want float64
	}
	var checks []check
	for name, m := range o.written[db] {
		span := (m.maxT-m.minT)/1000 + 60
		checks = append(checks, check{
			q:    fmt.Sprintf(`count(last_over_time({__name__=%q}[%ds]))`, name, span),
			at:   time.UnixMilli(m.maxT),
			want: float64(len(m.series)),
		})
	}
	o.mu.Unlock()

	ep := o.Endpoint(db)
	deadline := time.Now().Add(180 * time.Second)
	for _, c := range checks {
		for {
			got := math.NaN()
			res, err := ep.Instant(ctx, c.q, c.at)
			if err == nil {
				if v, ok := res.Value.(promql.Vector); ok && len(v) == 1 {
					got = v[0].F
				}
			}
			if got == c.want {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("openobserve: %s at %s: got %v (err %v), want %v after 180s", c.q, c.at.UTC().Format(time.RFC3339), got, err, c.want)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
	}
	return nil
}

// OpenObserveVersion returns the version printed by the binary.
func OpenObserveVersion(bin string) (string, error) {
	out, err := exec.Command(bin, "--version").Output()
	return strings.TrimSpace(string(out)), err
}
