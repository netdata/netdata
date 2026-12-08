// SPDX-License-Identifier: GPL-3.0-or-later

package otelcol_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	logsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	_ "google.golang.org/grpc/encoding/gzip" // The Collector exporter uses gzip by default.
)

const pipeline = "otelcol:collector:pipeline"

// Run with NETDATA_OTELCOL_PLUGIN_BIN pointing to a built plugin:
//
//	NETDATA_OTELCOL_PLUGIN_BIN=/path/to/otelcol.plugin go -C tests/otelcol test -v -count=1
//
// Place netdata-otelcol and nd-run beside the plugin, and build the plugin with
// -ldflags "-X github.com/netdata/netdata/go/plugins/pkg/buildinfo.NetdataBinDir=<that directory>"
// so that it finds nd-run there; the Go Tests workflow builds them this way.
// The tests need loopback sockets and permission to run ps.
func TestPipelineLifecycle(t *testing.T) {
	f := newFixture(t)
	const discovered = pipeline + ":discovered"
	const dynamic = pipeline + ":dynamic"
	const conflict = pipeline + ":conflict"

	a := os.Getenv("NETDATA_TEST_OTEL_SYSLOG_ADDRESS")
	if a == "" {
		a = f.syslogEndpoint()
	}
	b := f.syslogEndpoint()
	input := filepath.Join(f.configDir, "input.log")
	f.write(input, "file-pipeline-initial\n")
	f.pipeline("discovered.yaml", a, "discovered", input)
	f.pipeline("dynamic.yaml", b, "dynamic", "")
	f.pipeline("updated.yaml", b, "updated", "")
	f.pipeline("conflict.yaml", a, "conflict", "")
	const privateValue = "private_validation_fixture_7d2c19"
	invalidPipeline := fmt.Sprintf("receivers: {%s: {}}\nservice: {pipelines: {logs: {receivers: [%s]}}}\n",
		privateValue, privateValue)
	f.write(filepath.Join(f.configDir, "otelcol", "pipelines", "invalid.yaml"), invalidPipeline)
	f.write(filepath.Join(f.configDir, "otelcol", "pipeline.conf"),
		"jobs:\n  - name: discovered\n    config_file: discovered.yaml\n")
	p := f.start()

	p.waitLine(0, "discovery of file-configured job", func(fields []string) bool {
		return len(fields) >= 3 && fields[0] == "CONFIG" && fields[1] == discovered && fields[2] == "create"
	})
	p.requireConfig(discovered, "discovered.yaml")
	p.call(discovered+" enable", "", 202)
	p.status(0, discovered, "running")
	f.sendSyslog(a, "discovered-initial")
	f.sink.requireLog(t, "discovered", "discovered-initial")
	f.sink.requireLog(t, "discovered", "file-pipeline-initial")
	discoveredPID := p.workerExcept(0)

	p.call(pipeline+" test dynamic", config("dynamic.yaml"), 200)
	p.call(pipeline+" add dynamic", config("dynamic.yaml"), 202)
	p.requireConfig(dynamic, "dynamic.yaml")
	p.call(dynamic+" enable", "", 202)
	p.status(0, dynamic, "running")
	f.sendSyslog(b, "dynamic-initial")
	f.sink.requireLog(t, "dynamic", "dynamic-initial")
	dynamicPID := p.workerExcept(discoveredPID)

	p.call(dynamic+" update", config("invalid.yaml"), 422)
	p.requireConfig(dynamic, "dynamic.yaml")
	p.requireWorkers(discoveredPID, dynamicPID)
	f.sendSyslog(b, "after-invalid-update")
	f.sink.requireLog(t, "dynamic", "after-invalid-update")

	// A second job pointing at a valid config for the occupied port passes
	// preflight, then fails when the Collector tries to bind the receiver.
	p.call(pipeline+" test conflict", config("conflict.yaml"), 200)
	p.call(pipeline+" add conflict", config("conflict.yaml"), 202)
	mark := p.mark()
	p.call(conflict+" enable", "", 202)
	p.status(mark, conflict, "failed")
	p.requireNoStatus(mark, conflict, "running")
	p.call(conflict+" remove", "", 200)
	p.requireWorkers(discoveredPID, dynamicPID)
	f.sendSyslog(a, "after-bind-failure")
	f.sink.requireLog(t, "discovered", "after-bind-failure")

	mark = p.mark()
	p.call(dynamic+" update", config("updated.yaml"), 202)
	p.status(mark, dynamic, "running")
	p.requireConfig(dynamic, "updated.yaml")
	requireStopped(t, dynamicPID)
	updatedPID := p.workerExcept(discoveredPID)
	f.sendSyslog(b, "after-valid-update")
	f.sink.requireLog(t, "updated", "after-valid-update")

	// A restart validates the edited file before replacing the running worker.
	f.write(filepath.Join(f.configDir, "otelcol", "pipelines", "updated.yaml"), invalidPipeline)
	p.call(dynamic+" restart", "", 422)
	p.requireWorkers(discoveredPID, updatedPID)
	f.sendSyslog(b, "after-invalid-restart")
	f.sink.requireLog(t, "updated", "after-invalid-restart")

	// Restart a job after changing its native YAML in place.
	f.pipeline("updated.yaml", b, "restarted", "")
	mark = p.mark()
	p.call(dynamic+" restart", "", 200)
	p.status(mark, dynamic, "running")
	requireStopped(t, updatedPID)
	restartedPID := p.workerExcept(discoveredPID)
	f.sendSyslog(b, "after-restart")
	f.sink.requireLog(t, "restarted", "after-restart")
	f.sendSyslog(a, "after-sibling-restart")
	f.sink.requireLog(t, "discovered", "after-sibling-restart")

	mark = p.mark()
	p.killWorker(restartedPID)
	p.status(mark, dynamic, "failed")
	requireStopped(t, restartedPID)
	p.requireWorkers(discoveredPID)
	f.sendSyslog(a, "after-sibling-exit")
	f.sink.requireLog(t, "discovered", "after-sibling-exit")

	mark = p.mark()
	p.call(dynamic+" restart", "", 200)
	p.status(mark, dynamic, "running")
	recoveredPID := p.workerExcept(discoveredPID)
	f.sendSyslog(b, "after-recovery")
	f.sink.requireLog(t, "restarted", "after-recovery")

	p.call(dynamic+" disable", "", 200)
	requireStopped(t, recoveredPID)
	p.call(dynamic+" remove", "", 200)
	p.call(dynamic+" get", "", 404)
	p.requireWorkers(discoveredPID)

	p.stop(false)
	requireStopped(t, discoveredPID)
	p.requireNoDiagnostic(privateValue)
}

func TestAbruptManagerExit(t *testing.T) {
	f := newFixture(t)
	endpoint := f.syslogEndpoint()
	f.pipeline("orphan.yaml", endpoint, "orphan", "")
	p := f.start()
	const id = pipeline + ":orphan"
	p.call(pipeline+" add orphan", config("orphan.yaml"), 202)
	p.call(id+" enable", "", 202)
	p.status(0, id, "running")
	f.sendSyslog(endpoint, "before-manager-exit")
	f.sink.requireLog(t, "orphan", "before-manager-exit")
	pid := p.workerExcept(0)
	p.stop(true)
	requireStopped(t, pid)

	conn, err := net.ListenPacket("udp4", endpoint)
	if err != nil {
		t.Fatalf("receiver port unavailable after Collector exit: %v", err)
	}
	conn.Close()
}

type fixture struct {
	t             *testing.T
	binary        string
	configDir     string
	exportAddress string
	sink          *logSink
	reserved      []net.PacketConn
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("NETDATA_TEST_OTEL_SYSLOG_PROTOCOL", "rfc5424")
	binary := os.Getenv("NETDATA_OTELCOL_PLUGIN_BIN")
	if binary == "" {
		t.Skip("set NETDATA_OTELCOL_PLUGIN_BIN to the built otelcol.plugin")
	}

	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{binary, filepath.Join(filepath.Dir(binary), "netdata-otelcol")} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
			t.Fatalf("expected executable %s: %v", path, err)
		}
	}

	configDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(configDir, "otelcol", "pipelines"), 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &logSink{logs: make(chan deliveredLog, 64)}
	server := grpc.NewServer()
	logsv1.RegisterLogsServiceServer(server, sink)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	return &fixture{t: t, binary: binary, configDir: configDir, exportAddress: listener.Addr().String(), sink: sink}
}

func (f *fixture) write(path, content string) {
	f.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) pipeline(file, syslogAddress, jobTag, logFile string) {
	f.t.Helper()
	receivers := fmt.Sprintf(`  syslog:
    udp:
      listen_address: %q
    protocol: ${env:NETDATA_TEST_OTEL_SYSLOG_PROTOCOL}
`, syslogAddress)
	pipelines := `    logs/syslog:
      receivers: [syslog]
      processors: [transform]
      exporters: [otlp_grpc]
`
	if logFile != "" {
		receivers += fmt.Sprintf(`  file_log:
    include: [%q]
    start_at: beginning
`, logFile)
		pipelines += `    logs/file:
      receivers: [file_log]
      processors: [transform]
      exporters: [otlp_grpc]
`
	}
	content := fmt.Sprintf(`receivers:
%sprocessors:
  transform:
    log_statements:
      - set(resource.attributes["test.job"], %q)
exporters:
  otlp_grpc:
    endpoint: %q
    tls:
      insecure: true
service:
  telemetry:
    metrics:
      level: none
  pipelines:
%s`, receivers, jobTag, f.exportAddress, pipelines)
	f.write(filepath.Join(f.configDir, "otelcol", "pipelines", file), content)
}

func (f *fixture) syslogEndpoint() string {
	f.t.Helper()
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		f.t.Fatal(err)
	}
	// Keep each reservation until start so the fixture cannot assign a
	// receiver port to two jobs. Release it before the workers start.
	f.reserved = append(f.reserved, conn)
	f.t.Cleanup(func() { _ = conn.Close() })
	return conn.LocalAddr().String()
}

func (f *fixture) sendSyslog(endpoint, body string) {
	f.t.Helper()
	conn, err := net.Dial("udp4", endpoint)
	if err != nil {
		f.t.Fatal(err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "<86>1 2026-01-01T00:00:00Z host test 42 ID - %s\n", body); err != nil {
		f.t.Fatal(err)
	}
}

func config(file string) string {
	payload, _ := json.Marshal(map[string]string{"config_file": file})
	return string(payload)
}

type deliveredLog struct {
	job  string
	body string
}

type logSink struct {
	logsv1.UnimplementedLogsServiceServer
	logs chan deliveredLog
	seen []deliveredLog
}

func (s *logSink) Export(ctx context.Context, req *logsv1.ExportLogsServiceRequest) (*logsv1.ExportLogsServiceResponse, error) {
	for _, resource := range req.GetResourceLogs() {
		var job string
		for _, attribute := range resource.GetResource().GetAttributes() {
			if attribute.GetKey() == "test.job" {
				job = attribute.GetValue().GetStringValue()
			}
		}
		for _, scope := range resource.GetScopeLogs() {
			for _, record := range scope.GetLogRecords() {
				body := record.GetBody().GetStringValue()
				for _, attribute := range record.GetAttributes() {
					if attribute.GetKey() == "message" {
						body = attribute.GetValue().GetStringValue()
					}
				}
				select {
				case s.logs <- deliveredLog{job: job, body: strings.TrimSpace(body)}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		}
	}
	return &logsv1.ExportLogsServiceResponse{}, nil
}

func (s *logSink) requireLog(t *testing.T, job, body string) {
	t.Helper()
	want := deliveredLog{job: job, body: body}
	if slices.Contains(s.seen, want) {
		return
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case got := <-s.logs:
			s.seen = append(s.seen, got)
			if got == want {
				return
			}
		case <-timer.C:
			t.Fatalf("missing OTLP log %+v, received %+v", want, s.seen)
		}
	}
}
