package target

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/prompb"

	"github.com/GreptimeTeam/promql-compat/internal/client"
)

// M3Engines map the PromQL engine to the coordinator's route prefix.
var M3Engines = map[string]string{
	"prometheus": "/prometheus/api/v1",
	"m3query":    "/m3query/api/v1",
}

// m3MaxFiles caps the open files of m3dbnode. It keeps every flushed block
// of the namespace open; a namespace with too many blocks exhausts the
// system file table and panics macOS instead of failing the process.
const m3MaxFiles = 8192

var m3Config = template.Must(template.New("m3").Parse(`coordinator:
  listenAddress: 127.0.0.1:{{.Port 0}}
  metrics:
    prometheus:
      handlerPath: /metrics
      listenAddress: 127.0.0.1:{{.Port 1}}
    sanitization: prometheus
    samplingRate: 1.0
db:
  hostID:
    resolver: config
    value: m3db_local
  listenAddress: 127.0.0.1:{{.Port 2}}
  clusterListenAddress: 127.0.0.1:{{.Port 3}}
  httpNodeListenAddress: 127.0.0.1:{{.Port 4}}
  httpClusterListenAddress: 127.0.0.1:{{.Port 5}}
  debugListenAddress: 127.0.0.1:{{.Port 6}}
  filesystem:
    filePathPrefix: {{.Path "db"}}
  discovery:
    type: config
    config:
      services:
        - service:
            service: m3db
            zone: embedded
            env: default_env
            cacheDir: {{.Path "kv"}}
            etcdClusters:
              - zone: embedded
                endpoints: [127.0.0.1:{{.Port 7}}]
      seedNodes:
        rootDir: {{.Path "etcd"}}
        listenPeerUrls: [http://127.0.0.1:{{.Port 8}}]
        listenClientUrls: [http://127.0.0.1:{{.Port 7}}]
        initialAdvertisePeerUrls: [http://127.0.0.1:{{.Port 8}}]
        advertiseClientUrls: [http://127.0.0.1:{{.Port 7}}]
        initialCluster:
          - hostID: m3db_local
            endpoint: http://127.0.0.1:{{.Port 8}}
`))

type m3ConfigData struct {
	Dir   string
	ports []int
}

func (d m3ConfigData) Port(i int) int { return d.ports[i] }

// Path returns a directory under Dir as a quoted YAML string: a plain
// scalar would end at " #". M3 expands ${VAR} after parsing YAML, so "$"
// is escaped as "$$".
func (d m3ConfigData) Path(sub string) (string, error) {
	b, err := json.Marshal(strings.ReplaceAll(filepath.Join(d.Dir, sub), "$", "$$"))
	return string(b), err
}

// M3Blocks sizes the namespace for samples written since t: one block,
// with a buffer past that makes every such sample a warm write. Cold writes
// lose samples on reads until a restart, and every block in the retention
// period is flushed and kept open, empty or not.
func M3Blocks(since time.Time) (block, bufferPast time.Duration) {
	block = time.Since(since).Truncate(24*time.Hour) + 8*24*time.Hour
	return block, block - 24*time.Hour
}

// LaunchM3 starts m3dbnode with an embedded etcd and coordinator on
// port..port+8, then creates a single-shard namespace with the block size
// (also its retention) and buffer past from M3Blocks.
func LaunchM3(ctx context.Context, bin string, port int, workDir string, keepData bool, block, bufferPast time.Duration) (*Process, error) {
	ports := make([]int, 9)
	for i := range ports {
		ports[i] = port + i
	}
	var cfgErr error
	proc, err := launch(ctx, "m3", workDir, ports, "/health", keepData, func(dataDir string) *exec.Cmd {
		// m3dbnode creates a missing cache directory with mode 0.
		cfgErr = os.Mkdir(filepath.Join(dataDir, "kv"), 0o755)
		var b bytes.Buffer
		if cfgErr == nil {
			cfgErr = m3Config.Execute(&b, m3ConfigData{Dir: dataDir, ports: ports})
		}
		cfg := filepath.Join(dataDir, "m3.yml")
		if cfgErr == nil {
			cfgErr = os.WriteFile(cfg, b.Bytes(), 0o644)
		}
		return exec.Command("/bin/sh", "-c", fmt.Sprintf(`ulimit -n %d && exec "$0" -f "$1"`, m3MaxFiles), bin, cfg)
	})
	if cfgErr != nil {
		if proc != nil {
			proc.Stop()
		}
		return nil, fmt.Errorf("m3 config: %w", cfgErr)
	}
	if err != nil {
		return nil, err
	}
	if err := m3Setup(ctx, proc.HTTP, ports[2], block, bufferPast); err != nil {
		proc.Stop()
		return nil, err
	}
	return proc, nil
}

const m3Namespace = "default"

// m3Setup creates the namespace and placement, and waits until the shard is
// available and the namespace ready.
func m3Setup(ctx context.Context, base string, dbPort int, block, bufferPast time.Duration) error {
	hours := func(d time.Duration) string { return fmt.Sprintf("%dh", int(d.Hours())) }
	ns := map[string]any{
		"name": m3Namespace,
		"options": map[string]any{
			"bootstrapEnabled": true, "flushEnabled": true, "writesToCommitLog": true,
			"cleanupEnabled": true, "snapshotEnabled": true, "repairEnabled": false,
			"retentionOptions": map[string]any{
				"retentionPeriodDuration": hours(block),
				"blockSizeDuration":       hours(block),
				"bufferFutureDuration":    "10m",
				"bufferPastDuration":      hours(bufferPast),
			},
			"indexOptions":       map[string]any{"enabled": true, "blockSizeDuration": hours(block)},
			"aggregationOptions": map[string]any{"aggregations": []any{map[string]any{"aggregated": false}}},
		},
	}
	if _, err := m3Post(ctx, base+"/api/v1/services/m3db/namespace", ns); err != nil {
		return fmt.Errorf("m3 namespace: %w", err)
	}
	placement := map[string]any{
		"num_shards": 1, "replication_factor": 1,
		"instances": []any{map[string]any{
			"id": "m3db_local", "isolation_group": "local", "zone": "embedded", "weight": 1,
			"endpoint": addr(dbPort), "hostname": "localhost", "port": dbPort,
		}},
	}
	if _, err := m3Post(ctx, base+"/api/v1/services/m3db/placement/init", placement); err != nil {
		return fmt.Errorf("m3 placement: %w", err)
	}
	deadline := time.Now().Add(120 * time.Second)
	var last error
	for {
		if last = m3Ready(ctx, base); last == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("m3 not ready after 120s: %w", last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func m3Ready(ctx context.Context, base string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/services/m3db/placement", nil)
	if err != nil {
		return err
	}
	resp, err := httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("placement: %s", resp.Status)
	}
	var p struct {
		Placement struct {
			Instances map[string]struct {
				Shards []struct {
					State string `json:"state"`
				} `json:"shards"`
			} `json:"instances"`
		} `json:"placement"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&p); err != nil {
		return fmt.Errorf("decode placement: %w", err)
	}
	shards := 0
	for _, in := range p.Placement.Instances {
		for _, s := range in.Shards {
			shards++
			if s.State != "AVAILABLE" {
				return fmt.Errorf("shard %s", s.State)
			}
		}
	}
	if shards != 1 {
		return fmt.Errorf("placement has %d shards, want 1", shards)
	}
	_, err = m3Post(ctx, base+"/api/v1/services/m3db/namespace/ready", map[string]any{"name": m3Namespace})
	return err
}

func m3Post(ctx context.Context, url string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// M3 is a single-node M3 owned by the harness. The coordinator reads every
// namespace, so an instance holds exactly one dataset.
type M3 struct {
	base    string
	ep      client.Endpoint
	dataset string

	mu         sync.Mutex
	written    map[string]bool // series written, by label string
	minT, maxT int64
}

func NewM3(baseURL, engine string) (*M3, error) {
	prefix, ok := M3Engines[engine]
	if !ok {
		return nil, fmt.Errorf("unknown M3 engine %q", engine)
	}
	baseURL = strings.TrimRight(baseURL, "/")
	m := &M3{base: baseURL, written: map[string]bool{}, minT: math.MaxInt64, maxT: math.MinInt64}
	m.ep = client.Endpoint{
		WriteURL:   baseURL + "/api/v1/prom/remote/write",
		QueryURL:   baseURL + prefix,
		HTTP:       httpClient(),
		AfterWrite: m.wrote,
	}
	return m, nil
}

func (m *M3) wrote(ts []prompb.TimeSeries) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range ts {
		var lb labels.ScratchBuilder
		for _, l := range x.Labels {
			lb.Add(l.Name, l.Value)
		}
		lb.Sort()
		m.written[lb.Labels().String()] = true
		for _, s := range x.Samples {
			m.minT, m.maxT = min(m.minT, s.Timestamp), max(m.maxT, s.Timestamp)
		}
	}
}

func (m *M3) Name() string { return "m3" }

func (m *M3) Endpoint(string) *client.Endpoint {
	ep := m.ep
	return &ep
}

func (m *M3) CreateDB(_ context.Context, name string) error {
	if m.dataset != "" && m.dataset != name {
		return fmt.Errorf("M3 instance already holds dataset %s; it cannot isolate %s", m.dataset, name)
	}
	m.dataset = name
	return nil
}

// DropDB is a no-op: the instance and its data belong to this run.
func (m *M3) DropDB(context.Context, string) error { return nil }

// Ready waits until the index holds every written series. m3dbnode indexes
// new series asynchronously; a query before that silently misses them.
func (m *M3) Ready(ctx context.Context, _ string) error {
	m.mu.Lock()
	want, minT, maxT := len(m.written), m.minT, m.maxT
	m.mu.Unlock()
	if want == 0 {
		return nil
	}
	deadline := time.Now().Add(180 * time.Second)
	for {
		got, err := m.indexedSeries(ctx, minT, maxT)
		if err == nil && got == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("m3: %d of %d written series indexed after 180s (err %v)", got, want, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (m *M3) indexedSeries(ctx context.Context, minT, maxT int64) (int, error) {
	v := url.Values{
		"match[]": {`{__name__=~".+"}`},
		"start":   {strconv.FormatInt(minT/1000, 10)},
		"end":     {strconv.FormatInt(maxT/1000+1, 10)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.base+"/api/v1/series?"+v.Encode(), nil)
	if err != nil {
		return 0, err
	}
	resp, err := m.ep.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	var body struct {
		Data []map[string]string `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, fmt.Errorf("decode series: %w", err)
	}
	if resp.Header.Get("M3-Results-Limited") != "" {
		return 0, fmt.Errorf("series results limited: %s", resp.Header.Get("M3-Results-Limited"))
	}
	return len(body.Data), nil
}

var reM3Version = regexp.MustCompile(`Build Version:\s+(\S+)`)

// M3Version returns the build version m3dbnode logs on start; the binary has
// no version flag and the coordinator no buildinfo endpoint.
func M3Version(bin string) (string, error) {
	out, _ := exec.Command(bin, "-h").CombinedOutput()
	m := reM3Version.FindSubmatch(out)
	if m == nil {
		return "", fmt.Errorf("%s -h: no build version in %q", bin, out)
	}
	return string(m[1]), nil
}
