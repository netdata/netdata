// SPDX-License-Identifier: GPL-3.0-or-later

// Package daemon boots a completely stock netdata binary with a generated
// test configuration (dbengine under a scratch run dir, all collectors and
// subsystems off) and provides the corpus driver primitives: HTTP queries,
// the retention settle barrier, restart.
package daemon

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	autoPortAttempts = 5
	defaultTermWait  = 30 * time.Second
	defaultKillWait  = 5 * time.Second
)

var errProcessNotReaped = errors.New("daemon: failed startup process is not reaped")

// Options configures the daemon under test.
type Options struct {
	Binary           string // path to the stock netdata binary
	RunDir           string // scratch directory for etc/cache/lib/log
	Port             int    // 0 picks a free port
	StorageTiers     int    // defaults to 3
	DBEnginePageType string // empty keeps the stock Gorilla default; also accepts gorilla or raw
	StreamMemoryMode string // empty defaults to dbengine; also accepts ram or alloc
	// DisablePulse prevents internal chart creation when a dedicated fixture
	// needs deterministic chart construction order from the first boot.
	DisablePulse bool
	// TierRetentionMB caps a tier's dbengine disk quota (index = tier), so
	// its oldest datafiles rotate out while the tiers above keep more
	// history — the plan-switching scenario. Retention TIME knobs are
	// unusable at the fixed 2023 fixture epoch (wall-clock enforced), so
	// rotation has to be driven by VOLUME. The engine floors any quota at
	// RRDENG_MIN_DISK_SPACE_MB (25MiB).
	TierRetentionMB [3]int
	// TierGrouping sets "dbengine tier N update every iterations" (index
	// 1..2, default 60 each). Lowering it brings the tiers closer together
	// in points-per-second, which is what makes a tier ABOVE tier0 fill its
	// own quota with a fixture of practical size: at the default 60, tier1
	// would need ~60x more data than tier0 to rotate at all.
	TierGrouping [3]int
	// ReplicationStepSeconds, when non-zero, bounds the parent's per-request
	// replication window, so a streaming fixture can generate rows per
	// request instead of materializing millions of points.
	ReplicationStepSeconds int
}

// Daemon is one running netdata under test.
type Daemon struct {
	Opts      Options
	BaseURL   string
	Addr      string // host:port for streaming connections
	Hostname  string
	StreamKey string

	LaunchStartedAt time.Time
	process         daemonProcess
	processPID      int
	waitCh          chan error
	runtimeDir      string

	// Tests shorten these bounds; zero selects the production defaults.
	termTimeout time.Duration
	killTimeout time.Duration
}

type daemonProcess interface {
	Signal(os.Signal) error
	Kill() error
}

const netdataConfTemplate = `[global]
    hostname = %[2]s

[directories]
    config = %[1]s/etc
    stock config = %[1]s/stock
    stock data = %[1]s/stock
    web = %[1]s/web
    plugins = %[1]s/plugins
    cache = %[1]s/cache
    lib = %[1]s/lib
    log = %[1]s/log
    home = %[1]s/lib

[web]
    bind to = 127.0.0.1:%[3]d

[db]
    db = dbengine
    update every = 1
    storage tiers = %[4]d
    replication period = 3650d
    replication step = %[5]s
    dbengine tier 0 retention time = 0
    dbengine tier 1 retention time = 0
    dbengine tier 2 retention time = 0
%[6]s
[ml]
    enabled = no

[health]
    enabled = no

[registry]
    enabled = no

[plugins]
    enable running new plugins = no
    proc = no
    diskspace = no
    cgroups = no
    tc = no
    idlejitter = no
    statsd = no
    apps = no
    go.d = no
    charts.d = no
    python.d = no
    debugfs = no
    perf = no
    slabinfo = no
    ebpf = no
    systemd-journal = no
    network-viewer = no
    timex = no
    profile = no
`

const streamConfTemplate = `[stream]
    enabled = no

[%[1]s]
    enabled = yes
    type = api
    default memory mode = %[2]s
    health enabled by default = no
    replication period = 3650d
`

func validateOptions(o Options) error {
	switch o.DBEnginePageType {
	case "", "gorilla", "raw":
	default:
		return fmt.Errorf("daemon: invalid dbengine page type %q", o.DBEnginePageType)
	}

	switch o.StreamMemoryMode {
	case "", "dbengine", "ram", "alloc":
	default:
		return fmt.Errorf("daemon: invalid stream memory mode %q", o.StreamMemoryMode)
	}

	return nil
}

func streamMemoryMode(o Options) string {
	if o.StreamMemoryMode == "" {
		return "dbengine"
	}
	return o.StreamMemoryMode
}

// freePort asks the kernel for an unused localhost TCP port.
func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	return port, l.Close()
}

func newDaemonIdentity() (hostname, streamKey string, err error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("daemon: generate identity: %w", err)
	}
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80

	hostname = fmt.Sprintf("query-corpus-%x", raw[:8])
	streamKey = fmt.Sprintf(
		"%x-%x-%x-%x-%x",
		raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
	return hostname, streamKey, nil
}

func absoluteDir(dir string) (string, error) {
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	// Resolve symlinks before Abs cleans '..', preserving the selected directory.
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

// Start writes the test configuration under RunDir, boots the daemon in the
// foreground and waits until the HTTP API answers.
func Start(o Options) (*Daemon, error) {
	if o.StorageTiers <= 0 {
		o.StorageTiers = 3
	}
	if err := validateOptions(o); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(o.RunDir) {
		if o.RunDir == "" {
			o.RunDir = "."
		}
		if err := os.MkdirAll(o.RunDir, 0o755); err != nil {
			return nil, fmt.Errorf("daemon: run dir: %w", err)
		}
		var err error
		o.RunDir, err = absoluteDir(o.RunDir)
		if err != nil {
			return nil, fmt.Errorf("daemon: run dir: %w", err)
		}
	}

	// An in-tree binary may have an install prefix that does not exist.
	for _, sub := range []string{"etc", "stock", "web", "plugins", "cache", "lib", "log"} {
		if err := os.MkdirAll(filepath.Join(o.RunDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("daemon: run dir: %w", err)
		}
	}

	hostname, streamKey, err := newDaemonIdentity()
	if err != nil {
		return nil, err
	}
	streamConf := fmt.Sprintf(streamConfTemplate, streamKey, streamMemoryMode(o))
	if err := os.WriteFile(filepath.Join(o.RunDir, "etc", "stream.conf"), []byte(streamConf), 0o644); err != nil {
		return nil, fmt.Errorf("daemon: write stream.conf: %w", err)
	}
	// Opt out of anonymous statistics before first boot.
	if err := os.WriteFile(filepath.Join(o.RunDir, "etc", ".opt-out-from-anonymous-statistics"), nil, 0o644); err != nil {
		return nil, fmt.Errorf("daemon: write opt-out: %w", err)
	}

	return startWithPortRetries(
		o,
		func(attempt Options) (*Daemon, error) {
			return startAttempt(attempt, hostname, streamKey)
		},
		freePort,
		func(err error) bool {
			return !errors.Is(err, errProcessNotReaped) &&
				startupLogShowsBindCollision(o.RunDir)
		},
	)
}

func startWithPortRetries(
	o Options,
	start func(Options) (*Daemon, error),
	pickPort func() (int, error),
	retryable func(error) bool,
) (*Daemon, error) {
	if o.Port != 0 {
		return start(o)
	}

	var lastErr error
	for attempt := 1; attempt <= autoPortAttempts; attempt++ {
		port, err := pickPort()
		if err != nil {
			return nil, fmt.Errorf("daemon: select free port: %w", err)
		}
		candidate := o
		candidate.Port = port
		d, err := start(candidate)
		if err == nil {
			return d, nil
		}
		lastErr = err
		if !retryable(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf(
		"daemon: automatic port selection exhausted after %d bind collisions: %w",
		autoPortAttempts, lastErr)
}

func startAttempt(o Options, hostname, streamKey string) (*Daemon, error) {
	step := "3650d"
	if o.ReplicationStepSeconds > 0 {
		step = fmt.Sprintf("%ds", o.ReplicationStepSeconds)
	}
	extraDB := ""
	for tier, mb := range o.TierRetentionMB {
		if mb > 0 {
			extraDB += fmt.Sprintf("    dbengine tier %d retention size = %dMiB\n", tier, mb)
		}
	}
	for tier, every := range o.TierGrouping {
		if tier > 0 && every > 0 {
			extraDB += fmt.Sprintf("    dbengine tier %d update every iterations = %d\n", tier, every)
		}
	}
	if o.DBEnginePageType != "" {
		extraDB += fmt.Sprintf("    dbengine page type = %s\n", o.DBEnginePageType)
	}
	conf := fmt.Sprintf(netdataConfTemplate, o.RunDir, hostname, o.Port, o.StorageTiers, step, extraDB)
	if o.DisablePulse {
		conf = strings.Replace(conf, "[plugins]\n", "[plugins]\n    netdata pulse = no\n", 1)
		conf += "\n[pulse]\n    extended = no\n"
	}
	confPath := filepath.Join(o.RunDir, "etc", "netdata.conf")
	if err := os.WriteFile(confPath, []byte(conf), 0o644); err != nil {
		return nil, fmt.Errorf("daemon: write netdata.conf: %w", err)
	}

	d := &Daemon{
		Opts:      o,
		BaseURL:   fmt.Sprintf("http://127.0.0.1:%d", o.Port),
		Addr:      fmt.Sprintf("127.0.0.1:%d", o.Port),
		Hostname:  hostname,
		StreamKey: streamKey,
	}
	if err := d.launch(); err != nil {
		if d.process != nil {
			err = errors.Join(err, errProcessNotReaped)
		}
		return nil, err
	}
	return d, nil
}

func (d *Daemon) cleanupRuntime() error {
	if d.runtimeDir == "" {
		return nil
	}
	err := os.RemoveAll(d.runtimeDir)
	if err == nil {
		d.runtimeDir = ""
	}
	return err
}

func validateRuntimeSocketPaths(runDir string) error {
	maxPathBytes := len(syscall.RawSockaddrUnix{}.Path) - 1
	// The CLI socket is the daemon's only pathname socket; external collectors are disabled.
	path := filepath.Join(runDir, "netdata.pipe")
	if len(path) > maxPathBytes {
		return fmt.Errorf("daemon: IPC socket path %q is %d bytes, exceeds the %d-byte Unix-socket limit; set TMPDIR to a shorter directory",
			path, len(path), maxPathBytes)
	}
	return nil
}

func (d *Daemon) launch() (err error) {
	// Test subdirectory names can exceed Unix-socket limits; keep IPC paths short.
	runtimeParent, err := absoluteDir(os.TempDir())
	if err != nil {
		return fmt.Errorf("daemon: runtime directory: %w", err)
	}
	runDir, err := os.MkdirTemp(runtimeParent, "qc-ipc-")
	if err != nil {
		return fmt.Errorf("daemon: runtime directory: %w", err)
	}
	d.runtimeDir = runDir
	defer func() {
		if err != nil && d.process == nil {
			err = errors.Join(err, d.cleanupRuntime())
		}
	}()
	if err := validateRuntimeSocketPaths(runDir); err != nil {
		return err
	}
	confPath := filepath.Join(d.Opts.RunDir, "etc", "netdata.conf")
	cmd := exec.Command(d.Opts.Binary, "-D", "-c", confPath)
	// CLI startup unlinks its socket, so inherited runtime paths must never reach a test daemon.
	cmd.Env = append(os.Environ(), "NETDATA_RUN_DIR="+runDir, "NETDATA_PIPENAME="+filepath.Join(runDir, "netdata.pipe"))
	stdout, err := os.Create(filepath.Join(d.Opts.RunDir, "log", "stdout.log"))
	if err != nil {
		return fmt.Errorf("daemon: stdout log: %w", err)
	}
	cmd.Stdout = stdout
	cmd.Stderr = stdout
	d.LaunchStartedAt = time.Now()
	if err := cmd.Start(); err != nil {
		stdout.Close()
		return fmt.Errorf("daemon: start %s: %w", d.Opts.Binary, err)
	}
	d.process = cmd.Process
	d.processPID = cmd.Process.Pid
	d.waitCh = make(chan error, 1)
	go func() {
		d.waitCh <- cmd.Wait()
		stdout.Close()
	}()

	// wait for the HTTP API; the probe needs its own timeout so a daemon
	// that accepts TCP but never answers cannot hang the readiness loop
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	var lastProbeErr error
	for {
		info, err := getJSONWithClient(client, d.BaseURL+"/api/v1/info")
		if err == nil {
			if err := infoHasDaemonIdentity(info, d.Hostname); err == nil {
				return nil
			} else {
				lastProbeErr = err
			}
		} else {
			lastProbeErr = err
		}
		select {
		case werr := <-d.waitCh:
			// the process is already reaped; make a later Stop() a no-op
			// instead of blocking forever on the drained wait channel
			d.process = nil
			d.processPID = 0
			return fmt.Errorf(
				"daemon: exited during startup: %v; last readiness probe: %v (see %s/log/stdout.log)",
				werr, lastProbeErr, d.Opts.RunDir)
		default:
		}
		if time.Now().After(deadline) {
			stopErr := d.Stop()
			return errors.Join(
				fmt.Errorf(
					"daemon: correct HTTP API identity not ready after 60s: %v (see %s/log/stdout.log)",
					lastProbeErr, d.Opts.RunDir),
				stopErr)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func infoHasDaemonIdentity(doc map[string]any, hostname string) error {
	uid, ok := doc["uid"].(string)
	if !ok || uid == "" {
		return fmt.Errorf("daemon: /api/v1/info has no local uid")
	}
	statuses, ok := doc["mirrored_hosts_status"].([]any)
	if !ok {
		return fmt.Errorf("daemon: /api/v1/info has no mirrored_hosts_status array")
	}

	matches := 0
	for i, statusAny := range statuses {
		status, ok := statusAny.(map[string]any)
		if !ok {
			return fmt.Errorf("daemon: mirrored_hosts_status[%d] is not an object", i)
		}
		gotHostname, hostOK := status["hostname"].(string)
		hops, hopsOK := status["hops"].(float64)
		reachable, reachableOK := status["reachable"].(bool)
		guid, guidOK := status["guid"].(string)
		if !hostOK || !hopsOK || math.IsNaN(hops) || math.IsInf(hops, 0) ||
			math.Trunc(hops) != hops || !reachableOK || !guidOK {
			return fmt.Errorf("daemon: malformed mirrored_hosts_status[%d]: %v", i, status)
		}
		if gotHostname == hostname && hops == 0 && reachable && guid == uid {
			matches++
		}
	}
	if matches != 1 {
		return fmt.Errorf(
			"daemon: /api/v1/info has %d reachable local entries for hostname %q, want exactly one",
			matches, hostname)
	}
	return nil
}

func startupLogShowsBindCollision(runDir string) bool {
	log, err := os.ReadFile(filepath.Join(runDir, "log", "stdout.log"))
	if err != nil {
		return false
	}
	text := string(log)
	return strings.Contains(text, "Cannot bind to ip") ||
		(strings.Contains(text, "bind() on ip") && strings.Contains(text, "failed"))
}

// Stop terminates the daemon gracefully, escalating to SIGKILL.
func (d *Daemon) Stop() (err error) {
	defer func() {
		if d.process == nil {
			err = errors.Join(err, d.cleanupRuntime())
		}
	}()
	if d.process == nil {
		return nil
	}

	termWait := d.termTimeout
	if termWait <= 0 {
		termWait = defaultTermWait
	}
	killWait := d.killTimeout
	if killWait <= 0 {
		killWait = defaultKillWait
	}

	termErr := d.process.Signal(syscall.SIGTERM)
	if errors.Is(termErr, os.ErrProcessDone) {
		termErr = nil
	}
	select {
	case waitErr := <-d.waitCh:
		d.process = nil
		d.processPID = 0
		return errors.Join(termErr, waitErr)
	case <-time.After(termWait):
	}

	killErr := d.process.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	select {
	case <-d.waitCh:
		d.process = nil
		d.processPID = 0
		return errors.Join(termErr, killErr)
	case <-time.After(killWait):
		return errors.Join(
			termErr,
			killErr,
			fmt.Errorf("daemon: process PID %d did not deliver reap result within %s after SIGKILL",
				d.processPID, killWait))
	}
}

// Restart stops the daemon and boots it again on the same run dir and port,
// exercising the journal-replay read path.
func (d *Daemon) Restart() error {
	if err := d.Stop(); err != nil {
		return err
	}
	return d.launch()
}

// queryClient bounds every corpus query: no legitimate corpus query takes
// more than a few seconds, so a stalled daemon fails the test crisply
// instead of hanging it until the go test framework panics.
var queryClient = &http.Client{Timeout: 30 * time.Second}

// getRawBody performs a bounded GET and returns the raw response body.
func getRawBody(u string) ([]byte, error) {
	return getRawBodyWithClient(queryClient, u)
}

func getRawBodyWithClient(client *http.Client, u string) ([]byte, error) {
	resp, err := client.Get(u)
	if err != nil {
		return nil, fmt.Errorf("daemon: GET %s: %w", u, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("daemon: read %s: %w", u, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daemon: GET %s: HTTP %d: %s", u, resp.StatusCode, body)
	}
	return body, nil
}

// getJSON performs a bounded GET and parses the JSON response.
func getJSON(u string) (map[string]any, error) {
	return getJSONWithClient(queryClient, u)
}

func getJSONWithClient(client *http.Client, u string) (map[string]any, error) {
	body, err := getRawBodyWithClient(client, u)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("daemon: parse %s: %w (body %q)", u, err, truncate(body, 300))
	}
	return doc, nil
}

// DataV1Raw queries /host/<host>/api/v1/data and returns the raw response
// body — the classic formatter surface (csv, tsv, ssv, html, arrays…)
// asserted byte-level by the formatter layer.
func (d *Daemon) DataV1Raw(host string, params url.Values) (string, error) {
	body, err := getRawBody(fmt.Sprintf("%s/host/%s/api/v1/data?%s", d.BaseURL, url.PathEscape(host), params.Encode()))
	return string(body), err
}

// DataV3All queries /api/v3/data (all nodes of the agent) with the given
// parameters — the multi-node query surface used by group-by layers.
func (d *Daemon) DataV3All(params url.Values) (map[string]any, error) {
	return getJSON(fmt.Sprintf("%s/api/v3/data?%s", d.BaseURL, params.Encode()))
}

// DataV3 queries /host/<host>/api/v3/data with the given parameters and
// returns the parsed JSON document.
func (d *Daemon) DataV3(host string, params url.Values) (map[string]any, error) {
	return getJSON(fmt.Sprintf("%s/host/%s/api/v3/data?%s", d.BaseURL, url.PathEscape(host), params.Encode()))
}

// HostJSON queries an arbitrary /host/<host>/<endpoint> API path (e.g.
// "api/v2/weights") and returns the parsed JSON document.
func (d *Daemon) HostJSON(host, endpoint string, params url.Values) (map[string]any, error) {
	return getJSON(fmt.Sprintf("%s/host/%s/%s?%s", d.BaseURL, url.PathEscape(host), endpoint, params.Encode()))
}

// PromQL queries the fleet when host is empty, or one child's retained metrics.
func (d *Daemon) PromQL(host string, ranged bool, params url.Values) (map[string]any, error) {
	endpoint := "api/v1/query"
	if ranged {
		endpoint += "_range"
	}
	if host != "" {
		return d.HostJSON(host, endpoint, params)
	}
	return getJSON(d.BaseURL + "/" + endpoint + "?" + params.Encode())
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

// DataParams returns the corpus defaults for a tier0 read-back query on one
// context: absolute window (after, before] with the given bucket count
// (points = window / update_every for identity read-back).
func DataParams(context string, after, before, points int64) url.Values {
	return url.Values{
		"scope_contexts": {context},
		"after":          {strconv.FormatInt(after, 10)},
		"before":         {strconv.FormatInt(before, 10)},
		"points":         {strconv.FormatInt(points, 10)},
		"time_group":     {"average"},
		"group_by":       {"dimension"},
		"aggregation":    {"avg"},
		"format":         {"json2"},
		"options":        {"jsonwrap"},
	}
}

// DataParamsTier returns a forced-tier read-back query: tier=N pins the
// query plan to that tier (RRDR_OPTION_SELECTED_TIER — no tier switching, no
// cross-tier gap filling) and natural points snap the view update_every to
// the tier granularity, so an aligned window reads back one bucket per tier
// point. timeGroup selects which STORAGE_POINT field the value carries
// (query-execute.c tier fetch): sum, min, max, or average (= sum/count).
func DataParamsTier(context string, tier int, after, before, points int64, timeGroup string) url.Values {
	p := DataParams(context, after, before, points)
	p.Set("tier", strconv.Itoa(tier))
	p.Set("time_group", timeGroup)
	return p
}

// Retention is the db window the daemon reports for one query.
type Retention struct {
	FirstEntry int64
	LastEntry  int64
}

// QueryRetention extracts db.first_entry/db.last_entry from a json2 reply.
func QueryRetention(doc map[string]any) (Retention, bool) {
	db, ok := doc["db"].(map[string]any)
	if !ok {
		return Retention{}, false
	}
	first, ok1 := jsonInt64(db["first_entry"])
	last, ok2 := jsonInt64(db["last_entry"])
	if !ok1 || !ok2 {
		return Retention{}, false
	}
	return Retention{FirstEntry: first, LastEntry: last}, true
}

func jsonInt64(value any) (int64, bool) {
	number, ok := value.(float64)
	if !ok || math.Trunc(number) != number ||
		number < -float64(uint64(1)<<63) || number >= float64(uint64(1)<<63) {
		return 0, false
	}
	return int64(number), true
}

// WaitRetention polls the context on host until the daemon reports exactly
// the expected retention window — the corpus settle barrier. It returns the
// last observed retention on timeout.
func (d *Daemon) WaitRetention(host, context string, first, last int64, timeout time.Duration) (Retention, error) {
	return d.waitRetention(host, context, first, last, timeout, DataParams(context, first-1, last, last-first+1))
}

// WaitStoredRetention checks the same catalogue bounds using just the final
// slot. It keeps benchmark readiness from warming the rest of the stored data.
func (d *Daemon) WaitStoredRetention(host, context string, first, last int64, timeout time.Duration) (Retention, error) {
	return d.waitRetention(host, context, first, last, timeout, DataParams(context, last-1, last, 1))
}

func (d *Daemon) waitRetention(host, context string, first, last int64, timeout time.Duration, params url.Values) (Retention, error) {
	deadline := time.Now().Add(timeout)
	var seen Retention
	// v3/data treats scope_nodes as a pattern even on a host-prefixed URL.
	// Resolve the URL host's GUID so hostname characters remain literal.
	for {
		if !params.Has("scope_nodes") {
			info, err := d.HostJSON(host, "api/v1/info", nil)
			if id, ok := info["uid"].(string); err == nil && ok && id != "" {
				params.Set("scope_nodes", id)
			}
		}
		if params.Has("scope_nodes") {
			doc, _ := d.DataV3(host, params)
			if ret, ok := QueryRetention(doc); ok {
				seen = ret
				if ret.FirstEntry == first && ret.LastEntry == last {
					return ret, nil
				}
			}
		}
		if time.Now().After(deadline) {
			return seen, fmt.Errorf("daemon: retention not settled on %s/%s after %s: have [%d,%d] want [%d,%d]",
				host, context, timeout, seen.FirstEntry, seen.LastEntry, first, last)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
