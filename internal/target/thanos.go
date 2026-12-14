package target

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/prometheus/prompb"

	"github.com/GreptimeTeam/promql-compat/internal/client"
)

// ThanosReceiveFlags keep every written sample: the harness writes one series
// after another, which the default 1h head window rejects as out of bounds,
// and retention prunes tenants whose newest sample is older than 15 days by
// wall clock, which both datasets are.
var ThanosReceiveFlags = []string{
	"--tsdb.retention=0d",
	"--tsdb.out-of-order.time-window=87600h",
	`--label=receive_replica="0"`,
}

// ThanosQueryFlags strip the labels receive attaches to every series (with a
// single replica, deduplication only drops them), turn a failed store into an
// error instead of an empty partial result, and refresh store metadata often:
// query skips a store whose advertised time range does not cover the query.
var ThanosQueryFlags = []string{
	"--query.replica-label=tenant_id",
	"--query.replica-label=receive_replica",
	"--no-query.partial-response",
	"--endpoint.info-timeout=500ms",
}

// ThanosEngineFlags select the PromQL engine; the Thanos engine silently
// falls back to the Prometheus engine on unsupported expressions unless told
// not to.
var ThanosEngineFlags = map[string][]string{
	"prometheus": nil,
	"thanos":     {"--query.promql-engine=thanos", "--query.disable-fallback"},
}

const thanosPortsPerSet = 6

// Thanos runs a `thanos receive` and `thanos query` pair per dataset. One
// shared pair cannot isolate datasets: query-side tenancy works by rewriting
// the PromQL text, so the tenant matcher shows up in absent() results.
type Thanos struct {
	bin, workDir string
	basePort     int
	keepData     bool
	engine       string

	mu   sync.Mutex
	sets map[string]*thanosSet
	used map[int]bool

	onCrash func(error)
}

// SetOnCrash makes f get the exit status of any process that exits other
// than through DropDB or Close.
func (t *Thanos) SetOnCrash(f func(error)) { t.onCrash = f }

type thanosSet struct {
	receive, query *Process
	slot           int
	ep             client.Endpoint

	mu   sync.Mutex
	minT int64 // earliest written sample; math.MaxInt64 before any write
}

func NewThanos(bin string, basePort int, workDir string, keepData bool, engine string) (*Thanos, error) {
	if _, ok := ThanosEngineFlags[engine]; !ok {
		return nil, fmt.Errorf("unknown Thanos engine %q", engine)
	}
	return &Thanos{bin: bin, workDir: workDir, basePort: basePort, keepData: keepData, engine: engine,
		sets: map[string]*thanosSet{}, used: map[int]bool{}}, nil
}

func (t *Thanos) Name() string { return "thanos" }

func (t *Thanos) CreateDB(ctx context.Context, name string) error {
	t.mu.Lock()
	if _, ok := t.sets[name]; ok {
		t.mu.Unlock()
		return fmt.Errorf("dataset %s exists", name)
	}
	slot := 0
	for t.used[slot] {
		slot++
	}
	t.used[slot] = true
	t.mu.Unlock()

	s, err := t.start(ctx, slot)
	if err != nil {
		t.mu.Lock()
		delete(t.used, slot)
		t.mu.Unlock()
		return err
	}
	t.mu.Lock()
	t.sets[name] = s
	t.mu.Unlock()
	return nil
}

func (t *Thanos) start(ctx context.Context, slot int) (*thanosSet, error) {
	p := t.basePort + slot*thanosPortsPerSet
	rHTTP, rGRPC, rWrite, rCapnp, qHTTP, qGRPC := p, p+1, p+2, p+3, p+4, p+5
	receive, err := launch(ctx, "thanos-receive", t.workDir, []int{rHTTP, rGRPC, rWrite, rCapnp}, "/-/ready", t.keepData, func(dataDir string) *exec.Cmd {
		args := append([]string{"receive",
			"--tsdb.path=" + dataDir,
			"--http-address=" + addr(rHTTP),
			"--grpc-address=" + addr(rGRPC),
			"--remote-write.address=" + addr(rWrite),
			"--receive.capnproto-address=" + addr(rCapnp),
		}, ThanosReceiveFlags...)
		return exec.Command(t.bin, args...)
	})
	if err != nil {
		return nil, err
	}
	query, err := launch(ctx, "thanos-query", t.workDir, []int{qHTTP, qGRPC}, "/-/ready", t.keepData, func(string) *exec.Cmd {
		args := append([]string{"query",
			"--http-address=" + addr(qHTTP),
			"--grpc-address=" + addr(qGRPC),
			fmt.Sprintf("--endpoint.sd-config=endpoints: [{address: %s, strict: true}]", addr(rGRPC)),
		}, ThanosQueryFlags...)
		args = append(args, ThanosEngineFlags[t.engine]...)
		return exec.Command(t.bin, args...)
	})
	if err != nil {
		receive.Stop()
		return nil, err
	}
	if t.onCrash != nil {
		for _, p := range []*Process{receive, query} {
			go func() {
				if err, ok := <-p.Crashed(); ok {
					t.onCrash(err)
				}
			}()
		}
	}
	s := &thanosSet{receive: receive, query: query, slot: slot, minT: math.MaxInt64}
	s.ep = client.Endpoint{
		WriteURL:   "http://" + addr(rWrite) + "/api/v1/receive",
		QueryURL:   query.HTTP + "/api/v1",
		HTTP:       httpClient(),
		AfterWrite: s.wrote,
	}
	return s, nil
}

func (s *thanosSet) wrote(ts []prompb.TimeSeries) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range ts {
		for _, p := range x.Samples {
			s.minT = min(s.minT, p.Timestamp)
		}
		for _, h := range x.Histograms {
			s.minT = min(s.minT, h.Timestamp)
		}
	}
}

func (t *Thanos) set(db string) *thanosSet {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sets[db]
}

func (t *Thanos) Endpoint(db string) *client.Endpoint {
	s := t.set(db)
	if s == nil {
		// Queries against an unknown dataset fail at connect time.
		return &client.Endpoint{WriteURL: "http://127.0.0.1:0", QueryURL: "http://127.0.0.1:0", HTTP: httpClient()}
	}
	ep := s.ep
	return &ep
}

// Ready waits until query routes to the receive store for the written time
// range; written samples are queryable on receive as soon as the write returns.
func (t *Thanos) Ready(ctx context.Context, db string) error {
	s := t.set(db)
	if s == nil {
		return fmt.Errorf("unknown dataset %s", db)
	}
	s.mu.Lock()
	minT := s.minT
	s.mu.Unlock()
	deadline := time.Now().Add(60 * time.Second)
	var last string
	for {
		ok, why, err := storeCovers(ctx, s.ep.HTTP, s.query.HTTP, minT)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		last = why
		if time.Now().After(deadline) {
			return fmt.Errorf("thanos query store not ready after 60s: %s", last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func storeCovers(ctx context.Context, hc *http.Client, queryBase string, minT int64) (bool, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, queryBase+"/api/v1/stores", nil)
	if err != nil {
		return false, "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, err.Error(), nil
	}
	defer resp.Body.Close()
	var body struct {
		Data map[string][]struct {
			Name      string  `json:"name"`
			LastError *string `json:"lastError"`
			MinTime   int64   `json:"minTime"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false, "", fmt.Errorf("decode /api/v1/stores: %w", err)
	}
	for _, stores := range body.Data {
		for _, st := range stores {
			switch {
			case st.LastError != nil:
				return false, fmt.Sprintf("store %s: %s", st.Name, *st.LastError), nil
			case minT != math.MaxInt64 && st.MinTime > minT:
				return false, fmt.Sprintf("store %s minTime %d > %d", st.Name, st.MinTime, minT), nil
			default:
				return true, "", nil
			}
		}
	}
	return false, "no store registered", nil
}

func (t *Thanos) DropDB(_ context.Context, name string) error {
	t.mu.Lock()
	s := t.sets[name]
	delete(t.sets, name)
	t.mu.Unlock()
	if s == nil {
		return nil
	}
	s.query.Stop()
	s.receive.Stop()
	t.mu.Lock()
	delete(t.used, s.slot)
	t.mu.Unlock()
	return nil
}

// Close stops every running pair.
func (t *Thanos) Close() {
	t.mu.Lock()
	names := make([]string, 0, len(t.sets))
	for n := range t.sets {
		names = append(names, n)
	}
	t.mu.Unlock()
	for _, n := range names {
		_ = t.DropDB(context.Background(), n)
	}
}

// ThanosVersion returns the first line of `thanos --version`.
func ThanosVersion(bin string) (string, error) {
	out, err := exec.Command(bin, "--version").CombinedOutput()
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return line, nil
}
