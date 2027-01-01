// Command promql-compat measures PromQL compatibility of GreptimeDB or VictoriaMetrics against
// the Prometheus engine and writes a report.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/GreptimeTeam/promql-compat/internal/corpus"
	"github.com/GreptimeTeam/promql-compat/internal/datagen"
	"github.com/GreptimeTeam/promql-compat/internal/par"
	"github.com/GreptimeTeam/promql-compat/internal/promref"
	"github.com/GreptimeTeam/promql-compat/internal/report"
	"github.com/GreptimeTeam/promql-compat/internal/result"
	"github.com/GreptimeTeam/promql-compat/internal/target"
)

func main() {
	var (
		greptimeBin = flag.String("greptime-bin", "", "start this greptime binary as the target (standalone, private data dir)")
		greptimeVer = flag.String("greptime-version", "", "download this GreptimeDB release (e.g. v1.2.1) and start it as the target")
		greptimeURL = flag.String("greptime-url", "", "use an already running GreptimeDB at this HTTP base URL")
		vmBin       = flag.String("vm-bin", "", "start this VictoriaMetrics single-node binary as the target (private data dir)")
		vmVer       = flag.String("vm-version", "", "download this VictoriaMetrics release (e.g. v1.153.0) and start it as the target")
		mimirBin    = flag.String("mimir-bin", "", "start this Mimir binary as the target (monolithic, private data dir)")
		mimirVer    = flag.String("mimir-version", "", "download this Mimir release (GitHub tag, e.g. mimir-3.2.7) and start it as the target")
		thanosBin   = flag.String("thanos-bin", "", "start this Thanos binary as the target (receive + query per dataset)")
		thanosVer   = flag.String("thanos-version", "", "download this Thanos release (e.g. v0.42.5) and start it as the target")
		thanosEng   = flag.String("thanos-engine", "prometheus", "Thanos: PromQL engine, prometheus or thanos (without fallback)")
		m3Bin       = flag.String("m3-bin", "", "start this m3dbnode binary as the target (single node with embedded coordinator, private data dir)")
		m3Ver       = flag.String("m3-version", "", "download this M3 release (e.g. v1.6.0) and start it as the target")
		m3Eng       = flag.String("m3-engine", "prometheus", "M3: PromQL engine, prometheus or m3query")
		o2Bin       = flag.String("openobserve-bin", "", "start this OpenObserve binary as the target (private data dir)")
		o2Ver       = flag.String("openobserve-version", "", "download this OpenObserve release (e.g. v1.2.0) and start it as the target")
		control     = flag.Bool("control", false, "run against the in-process Prometheus (harness self-check)")
		port        = flag.Int("port", 4600, "first port of a started target (GreptimeDB uses 4 consecutive ports, Mimir and OpenObserve 2, VictoriaMetrics 1, M3 9, Thanos 6 per dataset)")
		suites      = flag.String("suites", "corpus,compliance,fuzz", "comma-separated suites to run")
		filter      = flag.String("files", "", "corpus: only files whose name contains this substring")
		outDir      = flag.String("out", "", "output directory (default out/<timestamp>)")
		label       = flag.String("label", "", "free-form label for the report (e.g. branch name)")
		keepData    = flag.Bool("keep-data", false, "keep created databases and the data directory of a started target")
		fuzzCount   = flag.Int("fuzz-count", 2000, "fuzz: number of generated queries")
		fuzzSeed    = flag.Int64("fuzz-seed", 1, "fuzz: random seed")
		minimize    = flag.Bool("shrink", true, "fuzz: shrink failing queries to minimal repros (slow; not needed for rates)")
		workers     = flag.Int("parallel", 8, "concurrent cases (corpus: concurrent files)")
		probeQuery  = flag.String("probe", "", "print both results of these queries (separated by ';;') on the demo dataset and exit")
		probeTime   = flag.String("probe-time", "52m30s", "probe: offset from the dataset start, or from..to/step")
		probeData   = flag.String("probe-data", "", "probe: promqltest file whose load commands replace the demo dataset (times then count from 0)")
		gtConfig    = flag.String("greptime-config", "", "config file passed with -c to a started GreptimeDB")
		gtHeader    = flag.String("greptime-header", "", "GreptimeDB: extra 'Name: value' header on every query request")
		gtParams    = flag.String("greptime-params", "", "GreptimeDB: extra URL query parameters ('k=v&k2=v2') on every remote write and query request")
		explainLog  = flag.String("explain-log", "", "GreptimeDB: also plan every query with TQL EXPLAIN and append JSON lines to this file")
	)
	rerender := flag.String("rerender", "", "rewrite REPORT.md and REPORT.html next to this results.json and exit")
	compareA := flag.String("compare", "", "base results.json; with -against, print flipped cases and exit (status 1 on regressions)")
	compareB := flag.String("against", "", "new results.json for -compare")
	compareOut := flag.String("compare-html", "", "write a comparison page of the results.json files given as arguments, oldest first, to this file and exit")
	matrixOut := flag.String("matrix", "", "write MATRIX.md and MATRIX.html comparing the results.json files given as arguments side by side to this directory and exit")
	langFlag := flag.String("lang", "en", "report languages, comma-separated: en, zh; files in other languages than English get the language before the extension, e.g. REPORT.zh.md")
	flag.Parse()
	langs, err := report.ParseLangs(*langFlag)
	if err != nil {
		log.Fatal(err)
	}
	if *compareOut != "" || *matrixOut != "" {
		var written []string
		var err error
		if *compareOut != "" {
			written, err = compareHTML(*compareOut, flag.Args(), langs)
		} else {
			written, err = matrix(*matrixOut, flag.Args(), langs)
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(strings.Join(written, "\n"))
		return
	}
	if *compareA != "" {
		regressed, err := compareRuns(*compareA, *compareB)
		if err != nil {
			log.Fatal(err)
		}
		if regressed > 0 {
			os.Exit(1)
		}
		return
	}
	if *rerender != "" {
		raw, err := os.ReadFile(*rerender)
		if err != nil {
			log.Fatal(err)
		}
		var rep report.Report
		if err := json.Unmarshal(raw, &rep); err != nil {
			log.Fatal(err)
		}
		if _, err := writeReports(filepath.Dir(*rerender), &rep, langs); err != nil {
			log.Fatal(err)
		}
		fmt.Print(rep.Summary())
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// A target that dies mid-run would turn every later query into a
	// transport failure counted against its rate; abort instead.
	ctx, targetDied := context.WithCancelCause(ctx)
	defer targetDied(nil)
	watch := func(p *target.Process) {
		go func() {
			if err, ok := <-p.Crashed(); ok {
				targetDied(err)
			}
		}()
	}

	if *outDir == "" {
		*outDir = filepath.Join("out", time.Now().Format("20060102-150405"))
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		log.Fatal(err)
	}
	runID := "pc" + time.Now().Format("150405")

	var suiteNames []string
	for _, s := range strings.Split(*suites, ",") {
		if s = strings.TrimSpace(s); s != "" {
			if slices.Contains(suiteNames, s) {
				log.Fatalf("--suites: %s is listed twice", s)
			}
			suiteNames = append(suiteNames, s)
		}
	}

	sources := 0
	for _, set := range []bool{*control, *greptimeBin != "", *greptimeVer != "", *greptimeURL != "", *vmBin != "", *vmVer != "",
		*mimirBin != "", *mimirVer != "", *thanosBin != "", *thanosVer != "", *m3Bin != "", *m3Ver != "", *o2Bin != "", *o2Ver != ""} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		log.Fatal("exactly one of --control, --greptime-bin, --greptime-version, --greptime-url, --vm-bin, --vm-version, " +
			"--mimir-bin, --mimir-version, --thanos-bin, --thanos-version, --m3-bin, --m3-version, --openobserve-bin, --openobserve-version is required")
	}
	if *greptimeBin == "" && *greptimeVer == "" && *greptimeURL == "" &&
		(*gtConfig != "" || *gtHeader != "" || *gtParams != "" || *explainLog != "") {
		log.Fatal("--greptime-config, --greptime-header, --greptime-params and --explain-log need a GreptimeDB target")
	}
	if *greptimeURL != "" && *gtConfig != "" {
		log.Fatal("--greptime-config applies to a started GreptimeDB, not --greptime-url")
	}
	noCorpus := func(why string) {
		if *probeData != "" || (*probeQuery == "" && slices.Contains(suiteNames, "corpus")) {
			log.Fatal(why + "; the corpus suite and --probe-data are not supported")
		}
	}
	if *vmBin != "" || *vmVer != "" {
		// The corpus loads its data from the epoch.
		noCorpus("VictoriaMetrics accepts samples from 1970-01-02 only")
	}
	if *m3Bin != "" || *m3Ver != "" {
		noCorpus("M3 is sized for the demo dataset: its namespace keeps samples back to the dataset start only")
	}
	if *o2Bin != "" || *o2Ver != "" {
		noCorpus("OpenObserve reads remote write timestamps before 1971 as seconds and evaluates queries at time 0 at the current time")
	}
	fetch := func(product, tag string) string {
		log.Printf("fetching %s %s", product, tag)
		bin, err := target.Fetch(ctx, product, tag)
		if err != nil {
			log.Fatal(err)
		}
		log.Printf("using %s", bin)
		return bin
	}
	if *greptimeVer != "" {
		*greptimeBin = fetch("greptime", *greptimeVer)
	}
	if *vmVer != "" {
		*vmBin = fetch("victoriametrics", *vmVer)
	}
	if *mimirVer != "" {
		*mimirBin = fetch("mimir", *mimirVer)
	}
	if *thanosVer != "" {
		*thanosBin = fetch("thanos", *thanosVer)
	}
	if *m3Ver != "" {
		*m3Bin = fetch("m3", *m3Ver)
	}
	if *o2Ver != "" {
		*o2Bin = fetch("openobserve", *o2Ver)
	}
	started := func(proc *target.Process) {
		// log.Fatal skips deferred calls; never leave the server running.
		stopOnFatal = proc.Stop
		watch(proc)
		log.Printf("started pid %d at %s (log %s)", proc.Cmd.Process.Pid, proc.HTTP, proc.LogPath)
	}

	var (
		tgt     target.Target
		version string
		// In control mode the diff suites compare the server profile with
		// itself; the corpus needs the test profile its expectations assume.
		diffTgt      target.Target
		closeExplain = func() error { return nil }
	)
	switch {
	case *control:
		p, err := target.NewPromref(promref.ProfileTest)
		if err != nil {
			log.Fatal(err)
		}
		defer p.S.Close()
		ps, err := target.NewPromref(promref.ProfileServer)
		if err != nil {
			log.Fatal(err)
		}
		defer ps.S.Close()
		tgt, diffTgt, version = p, ps, "in-process Prometheus engine (control)"
	case *greptimeBin != "":
		work, _ := filepath.Abs(*outDir)
		proc, err := target.LaunchGreptime(ctx, *greptimeBin, *port, work, *keepData, *gtConfig)
		if err != nil {
			log.Fatal(err)
		}
		defer proc.Stop()
		started(proc)
		g := target.NewGreptime(proc.HTTP)
		if closeExplain, err = configureGreptime(g, *gtHeader, *gtParams, *explainLog); err != nil {
			fatal(err)
		}
		tgt = g
		version, _ = g.Version(ctx)
	case *greptimeURL != "":
		g := target.NewGreptime(*greptimeURL)
		var err error
		if closeExplain, err = configureGreptime(g, *gtHeader, *gtParams, *explainLog); err != nil {
			fatal(err)
		}
		tgt = g
		version, _ = g.Version(ctx)
	case *vmBin != "":
		v, err := target.VMVersion(*vmBin)
		if err != nil {
			log.Fatalf("%s --version: %v", *vmBin, err)
		}
		work, _ := filepath.Abs(*outDir)
		proc, err := target.LaunchVM(ctx, *vmBin, *port, work, *keepData)
		if err != nil {
			log.Fatal(err)
		}
		defer proc.Stop()
		started(proc)
		tgt = target.NewVM(proc.HTTP)
		version = v + " " + strings.Join(target.VMFlags, " ")
	case *mimirBin != "":
		work, _ := filepath.Abs(*outDir)
		proc, err := target.LaunchMimir(ctx, *mimirBin, *port, work, *keepData)
		if err != nil {
			log.Fatal(err)
		}
		defer proc.Stop()
		started(proc)
		m := target.NewMimir(proc.HTTP)
		v, err := m.Version(ctx)
		if err != nil {
			fatal(fmt.Sprintf("mimir buildinfo: %v", err))
		}
		tgt = m
		version = v + " " + strings.Join(target.MimirFlags, " ")
	case *thanosBin != "":
		v, err := target.ThanosVersion(*thanosBin)
		if err != nil {
			log.Fatalf("%s --version: %v", *thanosBin, err)
		}
		work, _ := filepath.Abs(*outDir)
		t, err := target.NewThanos(*thanosBin, *port, work, *keepData, *thanosEng)
		if err != nil {
			log.Fatal(err)
		}
		defer t.Close()
		stopOnFatal = t.Close
		t.SetOnCrash(targetDied)
		tgt = t
		version = fmt.Sprintf("%s engine=%s receive: %s query: %s", v, *thanosEng,
			strings.Join(target.ThanosReceiveFlags, " "),
			strings.Join(append(append([]string{}, target.ThanosQueryFlags...), target.ThanosEngineFlags[*thanosEng]...), " "))
	case *m3Bin != "":
		v, err := target.M3Version(*m3Bin)
		if err != nil {
			log.Fatal(err)
		}
		if _, ok := target.M3Engines[*m3Eng]; !ok {
			log.Fatalf("unknown --m3-engine %q", *m3Eng)
		}
		work, _ := filepath.Abs(*outDir)
		block, bufferPast := target.M3Blocks(datagen.DemoStart)
		proc, err := target.LaunchM3(ctx, *m3Bin, *port, work, *keepData, block, bufferPast)
		if err != nil {
			log.Fatal(err)
		}
		defer proc.Stop()
		started(proc)
		m, err := target.NewM3(proc.HTTP, *m3Eng)
		if err != nil {
			fatal(err)
		}
		tgt = m
		version = fmt.Sprintf("%s engine=%s namespace: block=retention=%s bufferPast=%s", v, *m3Eng, block, bufferPast)
	case *o2Bin != "":
		v, err := target.OpenObserveVersion(*o2Bin)
		if err != nil {
			log.Fatalf("%s --version: %v", *o2Bin, err)
		}
		work, _ := filepath.Abs(*outDir)
		proc, err := target.LaunchOpenObserve(ctx, *o2Bin, *port, work, *keepData)
		if err != nil {
			log.Fatal(err)
		}
		defer proc.Stop()
		started(proc)
		tgt = target.NewOpenObserve(proc.HTTP)
		version = v + " " + strings.Join(target.OpenObserveEnv, " ")
	}

	if diffTgt == nil {
		diffTgt = tgt
	}
	if *probeQuery != "" {
		err := probe(ctx, diffTgt, runID, strings.Split(*probeQuery, ";;"), *probeTime, *probeData)
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		if err != nil {
			fatal(err)
		}
		if err := closeExplain(); err != nil {
			fatal(err)
		}
		return
	}
	rep := &report.Report{
		Target:  tgt.Name(),
		Version: strings.TrimSpace(version),
		Label:   *label,
		Config:  runConfig(suiteNames, *filter, *fuzzCount, *fuzzSeed),
		Started: time.Now(),
	}
	if runtime.GOARCH != "amd64" {
		log.Printf("warning: the reference engine runs on %s, where some results differ from Prometheus on amd64; "+
			"build with GOARCH=amd64 for rates to publish", runtime.GOARCH)
	}
	var env *diffEnv
	for _, s := range suiteNames {
		var cases []result.Case
		var err error
		start := time.Now()
		switch s {
		case "corpus":
			cases, err = runCorpus(ctx, tgt, runID, *filter, *workers, *keepData)
		case "compliance", "fuzz":
			if env == nil {
				if env, err = newDiffEnv(ctx, diffTgt, runID, *keepData); err != nil {
					if ctx.Err() != nil {
						err = context.Cause(ctx)
					}
					fatal(fmt.Sprintf("load demo dataset: %v", err))
				}
				defer env.close()
			}
			cases, err = env.run(ctx, s, *fuzzCount, *fuzzSeed, *workers, *minimize)
		default:
			fatal(fmt.Sprintf("unknown suite %q", s))
		}
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		if err != nil {
			fatal(fmt.Sprintf("suite %s: %v", s, err))
		}
		log.Printf("suite %s: %d cases in %s", s, len(cases), time.Since(start).Round(time.Second))
		rep.Cases = append(rep.Cases, cases...)
	}
	rep.Finished = time.Now()

	raw, _ := json.MarshalIndent(rep, "", "  ")
	if err := os.WriteFile(filepath.Join(*outDir, "results.json"), raw, 0o644); err != nil {
		fatal(err)
	}
	written, err := writeReports(*outDir, rep, langs)
	if err != nil {
		fatal(err)
	}
	fmt.Print(rep.Summary())
	fmt.Printf("\nreport: %s\n", strings.Join(written, "\n        "))
	if err := closeExplain(); err != nil {
		fatal(err)
	}
	if *control {
		for i := range rep.Cases {
			if c := &rep.Cases[i]; !c.Excluded() && !c.Status.Passed() {
				fatal("control: in-scope cases failed; the harness disagrees with itself")
			}
		}
	}
}

func writeReports(dir string, rep *report.Report, langs []report.Lang) ([]string, error) {
	var written []string
	for _, l := range langs {
		md := filepath.Join(dir, l.FileName("REPORT.md"))
		if err := os.WriteFile(md, []byte(rep.Markdown(l)), 0o644); err != nil {
			return nil, err
		}
		page, err := rep.HTML(l)
		if err != nil {
			return nil, fmt.Errorf("render REPORT.html: %w", err)
		}
		html := filepath.Join(dir, l.FileName("REPORT.html"))
		if err := os.WriteFile(html, []byte(page), 0o644); err != nil {
			return nil, err
		}
		written = append(written, md, html)
	}
	return written, nil
}

// runConfig records what determines the cases, so a run can be reproduced
// and two runs checked for comparability.
func runConfig(suites []string, files string, fuzzCount int, fuzzSeed int64) report.Config {
	cfg := report.Config{Args: os.Args, Arch: runtime.GOARCH, Suites: suites, Files: files, FuzzCount: fuzzCount, FuzzSeed: fuzzSeed}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return cfg
	}
	for _, d := range bi.Deps {
		if d.Path == "github.com/prometheus/prometheus" {
			cfg.Reference = d.Version
		}
	}
	dirty := false
	for _, kv := range bi.Settings {
		switch kv.Key {
		case "vcs.revision":
			cfg.Harness = kv.Value
		case "vcs.modified":
			dirty = kv.Value == "true"
		}
	}
	if cfg.Harness != "" && dirty {
		cfg.Harness += "+dirty"
	}
	return cfg
}

// stopOnFatal stops the server started by the harness before a fatal exit.
var stopOnFatal = func() {}

func fatal(v ...any) {
	stopOnFatal()
	log.Fatal(v...)
}

func runCorpus(ctx context.Context, tgt target.Target, runID, filter string, workers int, keep bool) ([]result.Case, error) {
	all, err := corpus.Files()
	if err != nil {
		return nil, err
	}
	var files []string
	for _, f := range all {
		if filter == "" || strings.Contains(f, filter) {
			files = append(files, f)
		}
	}
	r := &corpus.Runner{Target: tgt, RunID: runID, KeepData: keep}
	perFile := make([][]result.Case, len(files))
	// The first failure aborts the remaining files; the others then fail on
	// the cancelled context, so only the first error is the cause.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
	)
	par.Do(len(files), workers, func(i int) {
		content, err := corpus.ReadFile(files[i])
		if err == nil {
			perFile[i], err = r.RunFile(runCtx, files[i], content)
		}
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
				cancel()
			}
			mu.Unlock()
		}
	})
	if firstErr != nil {
		return nil, firstErr
	}
	var cases []result.Case
	for i := range files {
		cases = append(cases, perFile[i]...)
	}
	return cases, ctx.Err()
}

// configureGreptime applies the GreptimeDB flags to g. The returned function
// closes the explain log and reports any error writing it.
func configureGreptime(g *target.Greptime, header, params, explainLog string) (func() error, error) {
	var name, value string
	if header != "" {
		var ok bool
		name, value, ok = strings.Cut(header, ":")
		if !ok {
			return nil, fmt.Errorf("--greptime-header %q: want 'Name: value'", header)
		}
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		g.SetHeader(name, value)
	}
	if params != "" {
		v, err := url.ParseQuery(params)
		if err != nil {
			return nil, fmt.Errorf("--greptime-params %q: %v", params, err)
		}
		if v.Has("db") {
			return nil, fmt.Errorf("--greptime-params: db is set by the harness")
		}
		// EXPLAIN passes experimental_narthex in x-greptime-hints, which makes
		// the server ignore x-greptime-hint-* headers.
		if explainLog != "" && v.Has("experimental_narthex") && strings.HasPrefix(strings.ToLower(name), "x-greptime-hint-") {
			return nil, fmt.Errorf("--greptime-header %s: use x-greptime-hints with experimental_narthex", name)
		}
		g.SetParams(v)
	}
	if explainLog == "" {
		return func() error { return nil }, nil
	}
	f, err := os.OpenFile(explainLog, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}
	g.SetExplainLog(f)
	return func() error {
		werr := g.ExplainErr()
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return fmt.Errorf("--explain-log: %w", werr)
		}
		return nil
	}, nil
}
