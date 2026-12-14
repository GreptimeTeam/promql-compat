package target

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"

	"github.com/GreptimeTeam/promql-compat/internal/client"
)

// MimirFlags are the Mimir flags the harness sets besides addresses and
// storage paths. Query engine, query sharding and splitting keep their
// defaults.
//   - The harness writes one series after another; without an out-of-order
//     window a tenant rejects samples more than 1h older than its newest one.
//   - The default ingestion rate limit rejects a dataset load with 429; 0
//     means a limit of 0, not unlimited.
//   - Queriers only ask ingesters for the last 13h; both datasets are older.
var MimirFlags = []string{
	"-ingester.out-of-order-time-window=87600h",
	"-distributor.ingestion-rate-limit=1e9",
	"-distributor.ingestion-burst-size=1000000000",
	"-querier.query-ingesters-within=0",
}

// mimirRings run in memory: a single process needs no memberlist, and the
// memberlist ring sometimes delays readiness by 15s.
var mimirRings = []string{
	"ingester.ring", "distributor.ring", "compactor.ring", "store-gateway.sharding-ring",
	"querier.ring", "ruler.ring", "query-scheduler.ring", "alertmanager.sharding-ring",
	"overrides-exporter.ring", "ingester.partition-ring",
}

// LaunchMimir starts Mimir in monolithic mode on port (HTTP) and port+1
// (gRPC) with filesystem storage under a private directory.
func LaunchMimir(ctx context.Context, bin string, port int, workDir string, keepData bool) (*Process, error) {
	return launch(ctx, "mimir", workDir, []int{port, port + 1}, "/ready", keepData, func(d string) *exec.Cmd {
		args := []string{
			"-target=all",
			"-server.http-listen-address=127.0.0.1", "-server.http-listen-port=" + strconv.Itoa(port),
			"-server.grpc-listen-address=127.0.0.1", "-server.grpc-listen-port=" + strconv.Itoa(port+1),
			"-common.storage.backend=filesystem",
			"-blocks-storage.filesystem.dir=" + d + "/blocks",
			"-ruler-storage.filesystem.dir=" + d + "/ruler",
			"-alertmanager-storage.filesystem.dir=" + d + "/alertmanager",
			"-blocks-storage.tsdb.dir=" + d + "/tsdb",
			"-blocks-storage.bucket-store.sync-dir=" + d + "/tsdb-sync",
			"-compactor.data-dir=" + d + "/compactor",
			"-ruler.rule-path=" + d + "/rules",
			"-activity-tracker.filepath=" + d + "/activity.log",
			"-ingester.ring.replication-factor=1",
			"-ingester.ring.min-ready-duration=0s",
			"-usage-stats.enabled=false",
			"-query-frontend.instance-addr=127.0.0.1",
		}
		for _, r := range mimirRings {
			args = append(args, "-"+r+".store=inmemory")
			if r != "ingester.partition-ring" {
				args = append(args, "-"+r+".instance-addr=127.0.0.1")
			}
		}
		return exec.Command(bin, append(args, MimirFlags...)...)
	})
}

// Mimir isolates datasets as tenants, created by the first write. Deleting a
// tenant only marks blocks in object storage, so DropDB is a no-op; the data
// directory belongs to this run.
type Mimir struct {
	BaseURL string
	hc      *http.Client
}

func NewMimir(baseURL string) *Mimir {
	return &Mimir{BaseURL: strings.TrimRight(baseURL, "/"), hc: httpClient()}
}

func (m *Mimir) Name() string { return "mimir" }

func (m *Mimir) Endpoint(db string) *client.Endpoint {
	return &client.Endpoint{
		WriteURL: m.BaseURL + "/api/v1/push",
		QueryURL: m.BaseURL + "/prometheus/api/v1",
		HTTP:     m.hc,
		Header:   http.Header{"X-Scope-Orgid": {db}},
	}
}

func (m *Mimir) CreateDB(context.Context, string) error { return nil }
func (m *Mimir) DropDB(context.Context, string) error   { return nil }

// Ready is a no-op: ingested samples are queryable once the write returns.
func (m *Mimir) Ready(context.Context, string) error { return nil }

func (m *Mimir) Version(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.BaseURL+"/api/v1/status/buildinfo", nil)
	if err != nil {
		return "", err
	}
	resp, err := m.hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var b struct {
		Data struct {
			Version  string `json:"version"`
			Revision string `json:"revision"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&b); err != nil {
		return "", fmt.Errorf("decode buildinfo: %w", err)
	}
	return b.Data.Version + " (" + b.Data.Revision + ")", nil
}
