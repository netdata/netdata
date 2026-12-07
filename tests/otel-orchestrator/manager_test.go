// SPDX-License-Identifier: GPL-3.0-or-later

package otelorchestrator_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type manager struct {
	t          *testing.T
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stderrPath string
	done       chan struct{}
	exitErr    error
	nextID     int
	mu         sync.Mutex
	lines      []string
}

func (f *fixture) start() *manager {
	t := f.t
	t.Helper()
	p := &manager{t: t, cmd: exec.Command(f.binary, "1"), done: make(chan struct{})}
	p.cmd.Env = append(os.Environ(),
		"NETDATA_USER_CONFIG_DIR="+f.configDir,
		"NETDATA_STOCK_CONFIG_DIR="+t.TempDir(),
		"NETDATA_LIB_DIR="+t.TempDir(),
	)
	p.stderrPath = filepath.Join(t.TempDir(), "orchestrator.log")
	stderr, err := os.OpenFile(p.stderrPath, os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()
	p.cmd.Stderr = stderr
	p.stdin, err = p.cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	for _, reserved := range f.reserved {
		if err := reserved.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		inResult := false
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "FUNCTION_RESULT_BEGIN ") {
				inResult = true
			}
			if !inResult && !strings.HasPrefix(line, "CONFIG ") {
				continue
			}
			p.mu.Lock()
			p.lines = append(p.lines, line)
			p.mu.Unlock()
			if line == "FUNCTION_RESULT_END" {
				inResult = false
			}
		}
		p.exitErr = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = p.stdin.Close()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			_ = p.cmd.Process.Kill()
			select {
			case <-p.done:
			case <-time.After(5 * time.Second):
				t.Error("manager output remained open after process exit")
			}
		}
		if t.Failed() {
			log, _ := os.ReadFile(p.stderrPath)
			t.Logf("plugin protocol:\n%s\nplugin stderr:\n%s", strings.Join(p.snapshot(), "\n"), log)
		}
	})
	return p
}

func (p *manager) stop(abrupt bool) {
	p.t.Helper()
	var err error
	if abrupt {
		err = p.cmd.Process.Kill()
	} else {
		_, err = io.WriteString(p.stdin, "QUIT\n")
	}
	if err != nil {
		p.t.Fatal(err)
	}
	select {
	case <-p.done:
		if !abrupt && p.exitErr != nil {
			p.t.Fatalf("manager QUIT exited with %v", p.exitErr)
		}
	case <-time.After(15 * time.Second):
		p.t.Fatal("manager did not exit")
	}
}

func (p *manager) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.lines)
}

func (p *manager) mark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.lines)
}

func (p *manager) wait(description string, pred func([]string) bool) {
	p.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if pred(p.snapshot()) {
			return
		}
		select {
		case <-p.done:
			p.t.Fatalf("manager exited while waiting for %s: %v", description, p.exitErr)
		default:
		}
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (p *manager) waitLine(from int, description string, pred func([]string) bool) {
	p.t.Helper()
	p.wait(description, func(lines []string) bool {
		for _, line := range lines[from:] {
			if pred(protocolFields(line)) {
				return true
			}
		}
		return false
	})
}

func protocolFields(line string) []string {
	fields := strings.Fields(line)
	for i, field := range fields {
		fields[i] = strings.Trim(field, "'\"")
	}
	return fields
}

func statusMatches(fields []string, id, status string) bool {
	return len(fields) == 4 && fields[0] == "CONFIG" && fields[1] == id &&
		strings.EqualFold(fields[2], "status") && fields[3] == status
}

func (p *manager) status(from int, id, want string) {
	p.t.Helper()
	p.waitLine(from, id+" status "+want, func(fields []string) bool {
		return statusMatches(fields, id, want)
	})
}

func (p *manager) requireNoStatus(from int, id, forbidden string) {
	p.t.Helper()
	for _, line := range p.snapshot()[from:] {
		if statusMatches(protocolFields(line), id, forbidden) {
			p.t.Fatalf("%s reported %s", id, forbidden)
		}
	}
}

func (p *manager) call(command, payload string, want int) string {
	p.t.Helper()
	p.nextID++
	id := fmt.Sprintf("test-%d", p.nextID)
	const source = "\"0xffff\" \"integration-test\""
	frame := fmt.Sprintf("FUNCTION %s 30 %q %s\n", id, "config "+command, source)
	if payload != "" {
		frame = fmt.Sprintf("FUNCTION_PAYLOAD %s 30 %q %s \"application/json\"\n%s\nFUNCTION_PAYLOAD_END\n",
			id, "config "+command, source, payload)
	}
	mark := p.mark()
	if _, err := io.WriteString(p.stdin, frame); err != nil {
		p.t.Fatal(err)
	}
	var code int
	var body string
	p.wait(command+" response", func(lines []string) bool {
		for i, line := range lines[mark:] {
			fields := protocolFields(line)
			if len(fields) < 3 || fields[0] != "FUNCTION_RESULT_BEGIN" || fields[1] != id {
				continue
			}
			begin := mark + i + 1
			for j, line := range lines[begin:] {
				if line == "FUNCTION_RESULT_END" {
					code, _ = strconv.Atoi(fields[2])
					body = strings.Join(lines[begin:begin+j], "\n")
					return true
				}
			}
		}
		return false
	})
	if code != want {
		p.t.Fatalf("%s responded with %d, want %d: %s", command, code, want, body)
	}
	return body
}

func (p *manager) requireConfig(id, file string) {
	p.t.Helper()
	body := p.call(id+" get", "", 200)
	var config struct {
		ConfigFile string `json:"config_file"`
	}
	if err := json.Unmarshal([]byte(body), &config); err != nil || config.ConfigFile != file {
		p.t.Fatalf("%s GET returned %q, want config_file %q (%v)", id, body, file, err)
	}
}

func (p *manager) requireNoDiagnostic(value string) {
	p.t.Helper()
	log, err := os.ReadFile(p.stderrPath)
	if err != nil {
		p.t.Fatal(err)
	}
	if strings.Contains(string(log), value) || strings.Contains(strings.Join(p.snapshot(), "\n"), value) {
		p.t.Fatal("Collector validation exposed a synthetic pipeline value")
	}
}

type process struct {
	pid, parent int
	state, name string
}

func processes(t *testing.T) map[int]process {
	t.Helper()
	out, err := exec.Command("ps", "-axo", "pid=,ppid=,stat=,comm=").Output()
	if err != nil {
		t.Fatal(err)
	}
	all := make(map[int]process)
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		pid, _ := strconv.Atoi(fields[0])
		parent, _ := strconv.Atoi(fields[1])
		all[pid] = process{pid: pid, parent: parent, state: fields[2], name: filepath.Base(strings.Join(fields[3:], " "))}
	}
	return all
}

func (p *manager) workers() []int {
	p.t.Helper()
	all := processes(p.t)
	workers := []int{}
	for _, proc := range all {
		if proc.name != "netdata-otelcol" || strings.HasPrefix(proc.state, "Z") {
			continue
		}
		for parent, ok := all[proc.parent]; ok && parent.pid > 1; parent, ok = all[parent.parent] {
			if parent.pid == p.cmd.Process.Pid {
				workers = append(workers, proc.pid)
				break
			}
		}
	}
	slices.Sort(workers)
	return workers
}

func (p *manager) workerExcept(sibling int) int {
	p.t.Helper()
	workers := p.workers()
	if sibling == 0 && len(workers) == 1 {
		return workers[0]
	}
	if sibling != 0 && len(workers) == 2 && slices.Contains(workers, sibling) {
		if workers[0] == sibling {
			return workers[1]
		}
		return workers[0]
	}
	p.t.Fatalf("expected one worker besides sibling PID %d, got %v", sibling, workers)
	return 0
}

func (p *manager) requireWorkers(want ...int) {
	p.t.Helper()
	slices.Sort(want)
	if got := p.workers(); !slices.Equal(got, want) {
		p.t.Fatalf("worker PIDs = %v, want %v", got, want)
	}
}

func (p *manager) killWorker(pid int) {
	p.t.Helper()
	if !slices.Contains(p.workers(), pid) {
		p.t.Fatalf("PID %d no longer belongs to this manager", pid)
	}
	worker, err := os.FindProcess(pid)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := worker.Kill(); err != nil {
		p.t.Fatal(err)
	}
}

func requireStopped(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		proc, exists := processes(t)[pid]
		// In a container whose PID 1 does not reap, a killed orphan can
		// remain as a zombie after releasing its sockets and resources.
		if !exists || proc.name != "netdata-otelcol" || strings.HasPrefix(proc.state, "Z") {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("Collector worker %d is still running", pid)
}
