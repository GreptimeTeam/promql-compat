# promql-compat

[![CI](https://github.com/GreptimeTeam/promql-compat/actions/workflows/ci.yml/badge.svg)](https://github.com/GreptimeTeam/promql-compat/actions/workflows/ci.yml)
[![Go version](https://img.shields.io/github/go-mod/go-version/GreptimeTeam/promql-compat)](go.mod)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

Measures PromQL compatibility of GreptimeDB, VictoriaMetrics, Grafana Mimir, Thanos, M3 and OpenObserve
against the Prometheus 3.15.0
engine (Go module `github.com/prometheus/prometheus` v0.315.0, embedded) and writes a report with
compatibility rates. Each run measures one target.

Data reaches both sides through Prometheus remote write. Targets are queried through their
Prometheus HTTP API (GreptimeDB: `/v1/prometheus/api/v1`, VictoriaMetrics and Thanos: `/api/v1`,
Mimir: `/prometheus/api/v1`, M3: `/prometheus/api/v1` or `/m3query/api/v1`, OpenObserve:
`/api/<org>/prometheus/api/v1`); the
reference is an in-process server built from the Prometheus remote write receiver, TSDB, PromQL
engine and API JSON codec, exposing the same API. The same HTTP client is used for all of them.

Agents: [SKILL.md](SKILL.md) describes how to run the harness, read a report, compare runs and
investigate a failing query.

## Suites

| Suite | Oracle | Data | Cases |
|---|---|---|---|
| `corpus` | Expected results in the upstream promqltest files (`promql/promqltest/testdata`) | `load` blocks of each file, one fresh database per load | 2243 eval commands |
| `compliance` | Prometheus engine, server defaults | Deterministic demo-service dataset (3 targets, 5s scrapes with jitter, a target outage with stale markers, a counter reset, a month boundary) | 539 queries from prometheus/compliance `promql-test-queries.yml`, 2 range + 3 instant evaluations each |
| `fuzz` | Prometheus engine, server defaults | Same demo dataset | Generated type-correct queries (default 2000, seed 1); failures are shrunk to minimal repros |

The corpus replays upstream promqltest semantics: each instant eval also runs `@`-modifier
variants and a range-mode self-check. Parsing and result comparison are forked unchanged from
upstream (`internal/corpus/promqltest.go`).

Cases are excluded from the rate when they need native histograms, start timestamps,
experimental PromQL features, or delayed `__name__` removal. `compliance` and `fuzz` cases are also
excluded when two reference instances disagree. The second instance gets the same series written in
reverse order, so answers that depend on the order series are read in (ties in `topk`, `bottomk` and `sort`,
float summation order) differ between the two. Excluded cases are reported separately.

## Usage

Requirements: Go 1.26 (the toolchain is fetched automatically).

```bash
go build -o bin/promql-compat ./cmd/promql-compat

# Download a GreptimeDB release, start a private standalone instance on ports 4600-4603 and run
# all suites.
./bin/promql-compat --greptime-version v1.2.1

# Same with a local binary, or against a running instance.
./bin/promql-compat --greptime-bin /path/to/greptime --label my-branch
./bin/promql-compat --greptime-url http://127.0.0.1:4000

# GreptimeDB with Narthex storage and the native PromQL engine (v1.4+), selected on remote write
# and query requests.
./bin/promql-compat --greptime-version v1.4.0-beta.1 --greptime-params experimental_narthex=true

# VictoriaMetrics single-node, downloaded or local, on port 4600. The corpus suite is not
# supported (see Limitations).
./bin/promql-compat --vm-version v1.158.0 --suites compliance,fuzz
./bin/promql-compat --vm-bin /path/to/victoria-metrics-prod --suites compliance,fuzz

# Grafana Mimir, monolithic, on ports 4600-4601.
./bin/promql-compat --mimir-version mimir-3.2.7

# Thanos: a receive and a query process per dataset, 6 ports each from 4600 on. The Thanos
# PromQL engine runs with fallback to the Prometheus engine disabled.
./bin/promql-compat --thanos-version v0.42.5
./bin/promql-compat --thanos-version v0.42.5 --thanos-engine thanos

# M3: m3dbnode with embedded etcd and coordinator on ports 4600-4608. The corpus suite is not
# supported. --m3-engine m3query selects M3's own PromQL engine.
./bin/promql-compat --m3-version v1.6.0 --suites compliance,fuzz
./bin/promql-compat --m3-version v1.6.0 --m3-engine m3query --suites compliance,fuzz

# OpenObserve single node on ports 4600-4601. The corpus suite is not supported.
./bin/promql-compat --openobserve-version v1.2.0 --suites compliance,fuzz

# Harness self-check: the reference against itself. Exits with status 1 if an in-scope case fails.
./bin/promql-compat --control
```

Build with `GOARCH=amd64` for rates to publish. The reference engine runs inside the harness, and some
results depend on the architecture: on arm64, Go fuses multiply-adds, which changes the last digits
of floats that `count_values` turns into labels, and `int64(NaN)` is 0, which changes `minute(NaN)`
from 30 to 0. The report header shows the architecture, `-compare` flags runs that differ in it, and
a run on another architecture logs a warning. An amd64 build runs on Apple silicon under Rosetta;
its `--<product>-version` flags then download amd64 targets, so pass a native one with
`--<product>-bin`.

```bash
GOARCH=amd64 go build -o bin/promql-compat-amd64 ./cmd/promql-compat
```

Output goes to `out/<timestamp>/` (`--out` to override): `REPORT.md`, `REPORT.html` and `results.json`.
`--lang en,zh` also writes the reports in Chinese, as `REPORT.zh.md` and `REPORT.zh.html`.

`--<product>-version` downloads the release for the current OS and architecture (GitHub release
assets; OpenObserve: `downloads.openobserve.ai`), checks it against the published sha256 and caches
the binary under the user cache directory (`promql-compat/<product>-<tag>-<os>-<arch>/`). The Mimir
tag includes its `mimir-` prefix. Exactly one target flag is required.

VictoriaMetrics is started with `-retentionPeriod=100y` (the demo dataset is dated 2026-02-28,
outside the default 1 month retention) and `-search.disableCache`. After loading a dataset the
harness calls `/internal/force_flush`; written samples are not searchable before that. The
compliance and fuzz suites share one load of the demo dataset.

Started targets get the flags below besides addresses and storage paths. Other settings, including
the query engine, keep their defaults. The report header lists them.

| Target | Datasets | Settings |
|---|---|---|
| Mimir | One tenant per dataset (`X-Scope-OrgID`) | `-ingester.out-of-order-time-window=87600h` (series are written one after another; the default rejects samples 1h older than the newest one), ingestion rate limit 1e9 with burst 1e9, `-querier.query-ingesters-within=0` (the default 13h excludes both datasets) |
| Thanos | A receive and a query process per dataset | receive: `--tsdb.out-of-order.time-window=87600h`, `--tsdb.retention=0d` (retention deletes tenants older than 15 days by wall clock); query: `--query.replica-label` for `tenant_id` and `receive_replica`, `--no-query.partial-response`, `--endpoint.info-timeout=500ms` |
| M3 | One instance per run, single namespace and shard | Namespace with one block of the dataset's age plus 8 days as block size and retention, and buffer past one day shorter, so the dataset is written as warm writes (cold writes lose samples on reads until a restart); `ulimit -n 8192` (m3dbnode keeps every block of the retention period open, and on macOS exhausting the system file table panics the kernel) |
| OpenObserve | One organization per dataset, basic auth | `ZO_MAX_FILE_RETENTION_TIME`, `ZO_FILE_PUSH_INTERVAL` and `ZO_MEM_PERSIST_INTERVAL` at 1 (PromQL reads older samples only from storage files), `ZO_RESULT_CACHE_ENABLED=false`, `ZO_FORMAT_STREAM_NAME_TO_LOWERCASE=false` |

After loading a dataset the harness waits until Thanos query routes to the receive store for the
written time range, until M3's index holds every written series, and until OpenObserve returns
every written series.

| Flag | Default | Meaning |
|---|---|---|
| `--suites` | `corpus,compliance,fuzz` | Suites to run |
| `--files` | | Corpus: only files whose name contains this substring |
| `--fuzz-count`, `--fuzz-seed` | `2000`, `1` | Fuzz size and seed; the same seed and harness revision yield the same query sequence |
| `--shrink` | `true` | Fuzz: shrink failing queries (slow; does not affect rates) |
| `--parallel` | `8` | Concurrent cases (corpus: concurrent files) |
| `--port` | `4600` | First port of a started target: GreptimeDB uses 4 consecutive ports, Mimir and OpenObserve 2, VictoriaMetrics 1, M3 9, Thanos 6 per dataset; the run aborts if any is busy |
| `--keep-data` | `false` | Keep the created databases and the data directory of a started target |
| `--greptime-params` | | GreptimeDB: URL query parameters (`k=v&k2=v2`) added to every remote write and query request |
| `--greptime-header` | | GreptimeDB: `Name: value` header added to every query request; remote write requests are not affected |
| `--greptime-config` | | GreptimeDB: config file passed with `-c` to a started instance (`--greptime-version`, `--greptime-bin`) |
| `--explain-log` | | GreptimeDB: also run `TQL EXPLAIN` for every query on the same time grid and with the same headers, and write one JSON line per query to this file; if the plan fails with the headers, the plan without them is recorded too |
| `--thanos-engine` | `prometheus` | Thanos: PromQL engine, `prometheus` or `thanos` |
| `--m3-engine` | `prometheus` | M3: PromQL engine, `prometheus` (the engine M3 vendors, Prometheus of November 2021) or `m3query` |
| `--lang` | `en` | Report languages, comma-separated: `en`, `zh`. Applies to run reports, `--rerender`, `-compare-html` and `-matrix`. Files in Chinese get `.zh` before the extension |

Other modes:

```bash
# Cases that flipped between two runs. Exits with status 1 if an in-scope case regressed.
./bin/promql-compat -compare out/a/results.json -against out/b/results.json

# One page showing how compatibility changes over two or more runs, oldest first: rates per run,
# cases fixed and regressed between consecutive runs, and the constructs that changed most.
./bin/promql-compat -compare-html out/history.html out/a/results.json out/b/results.json out/c/results.json

# Runs of different targets side by side: MATRIX.md and MATRIX.html in the given directory.
./bin/promql-compat -matrix out/matrix --lang en,zh out/greptimedb/results.json out/mimir/results.json out/vm/results.json

# Regenerate REPORT.md and REPORT.html from results.json.
./bin/promql-compat --rerender out/a/results.json

# Print both results of queries on the demo dataset (time is an offset from the dataset start,
# or from..to/step), or on the load blocks of a promqltest file (times count from 0).
./bin/promql-compat --greptime-url URL --probe 'rate(demo_cpu_usage_seconds_total[1m])' --probe-time 52m30s
./bin/promql-compat --greptime-url URL --probe-data repro.test --probe 'max(m)' --probe-time 0s
```

## Report

`REPORT.md` gives, per suite, the rate under several criteria:

- **Strict**: every query of the case matches.
- **Primary query**: only the query as written (for the corpus, without the `@` variants and the
  range-mode self-check).
- **Ignore negative timestamps**: checks failing only because the evaluation time is before 1970
  count as passed.
- **Values only**: checks whose result differs only in `__name__` count as passed.

Passed cases are split by evidence: *data* (at least one query returned a non-empty result on
both sides), *empty only* and *errors only*. The rate counts all three as passed.

The coverage table lists, per function, aggregation and binary operator, the in-scope cases using
it as passed/total and the passed cases with data. Every non-experimental function is listed, so
functions without cases show up.

It also lists outcomes by status, failure causes, the most frequent failure signatures, results
per corpus file or query template, and every in-scope failure with its first failing query.

`REPORT.html` is a self-contained one-page summary of the same run: rates per suite, the split of
failed cases into `__name__`-only and other failures, the constructs with the lowest pass rates,
and per suite the failure causes, excluded tags and top failure signatures. The full failure list
is only in `REPORT.md`.

`-matrix` compares runs of different targets without an order:

- the outcome of each run per suite, and the strict and `__name__`-ignoring rates; a suite a run
  did not run shows as *not run*;
- the pass rate of each construct per run, counted over the cases, matched by suite, ID and
  expression, that every run has in scope; the HTML page shows the constructs with at least 10
  cases in every run and the lowest pass rates first, `MATRIX.md` all of them;
- the cases that fail in at least two runs and in at least half of the runs that have them in
  scope; runs of the same database count separately;
- per run, the failure causes and top failure signatures.

Runs whose harness revision, reference, corpus file filter or fuzz settings differ from the first
run are flagged.

## Reproducing a run

`results.json` records the command line, the harness VCS revision (`+dirty` with uncommitted
changes; `unknown` in binaries built without VCS information), the Prometheus module version, the
architecture the reference ran on, the suites, the corpus file filter, and the fuzz count and seed. The report header shows them.
`-compare` prints the fields that differ between the two runs, and per suite the cases present in
only one run or in scope in only one; those cases are not compared.

## Limitations

- VictoriaMetrics rejects samples before 1970-01-02, and the corpus loads its data from the epoch,
  so the `corpus` suite and `--probe-data` are not supported for it. Its HTTP API has no dataset
  isolation; each run starts a private instance.
- M3 keeps samples back to the demo dataset's start only (see the table above), so the `corpus`
  suite and `--probe-data` are not supported for it. An instance holds one dataset.
- OpenObserve reads remote write timestamps before 1971 as seconds, and query times with a
  fraction or at 0 differently, so the `corpus` suite and `--probe-data` are not supported for it.
  It stores no NaN samples and stores ±Inf as ±MaxFloat64; these differences count as failures.
- `compliance` and `fuzz` compare floats with a relative tolerance of 1e-10, or 1e-6 for queries
  using `deriv`, `predict_linear`, `stddev`, `stdvar` or their `_over_time` forms, where equivalent
  implementations differ by up to 4e-8. In those queries a difference elsewhere below 1e-6 passes,
  as does any difference diluted below the tolerance by a larger addend. The corpus keeps
  upstream's 1e-6.
- Native histogram results are decoded from the API JSON form, which drops the schema; these cases
  are excluded.
- The reference runs with Prometheus server defaults for `compliance` and `fuzz`: 5m lookback,
  1m default subquery step, no experimental functions.
- GreptimeDB reads `db` only from the URL query string, so the client always sends it there.

## License

Apache-2.0. `internal/corpus/promqltest.go` and `internal/corpus/testdata` come from
prometheus/prometheus; `internal/compliance/promql-test-queries.yml` comes from
prometheus/compliance.
