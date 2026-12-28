// SPDX-License-Identifier: GPL-3.0-or-later

// Command call sends one Function call to a collector plugin over its stdin protocol, as the Netdata Agent does,
// and prints the JSON response.
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	restartDelay = time.Second
	stopTimeout  = 10 * time.Second
)

// IDs of the requests to the plugin.
const (
	enableUID = "enable"
	callUID   = "call"
)

type request struct {
	module   string
	function string // the public name, <module>:<method>
	args     string
	job      string
	timeout  time.Duration
	plugin   []string // the command that starts the plugin
}

func main() {
	req, err := parseRequest(os.Args[1:], os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "call: %v\n", err)
		os.Exit(2)
	}
	response, err := callPlugin(context.Background(), req, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "call %s: %v\n", req.function, err)
		os.Exit(1)
	}
	if _, err := os.Stdout.Write(response); err != nil {
		fmt.Fprintf(os.Stderr, "call: write the response: %v\n", err)
		os.Exit(1)
	}
}

func parseRequest(args []string, output io.Writer) (request, error) {
	var req request
	fs := flag.NewFlagSet("call", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&req.function, "function", "", "Function to call, <module>:<method>")
	fs.StringVar(&req.args, "args", "", "arguments of the Function, for example info or __job:local")
	fs.StringVar(&req.job, "job", "local", "name of the collector job to start")
	fs.DurationVar(&req.timeout, "timeout", 90*time.Second, "time limit for the job start and the call together")
	fs.Usage = func() {
		fmt.Fprintln(output, "Usage: call --function <module>:<method> [options] -- <plugin command>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return request{}, err
	}
	req.plugin = fs.Args()

	module, method, _ := strings.Cut(req.function, ":")
	req.module = module
	switch {
	case module == "" || method == "":
		return request{}, fmt.Errorf("--function %q is not <module>:<method>", req.function)
	case req.job == "":
		return request{}, errors.New("--job is empty")
	case req.timeout < time.Second:
		return request{}, errors.New("--timeout is shorter than one second")
	case len(req.plugin) == 0:
		return request{}, errors.New("the plugin command is missing")
	case strings.ContainsAny(req.function+req.args, "\"\r\n"):
		return request{}, errors.New("the protocol cannot carry double quotes and line breaks")
	}
	return req, nil
}

// callPlugin starts the plugin with only the requested job, calls the Function and stops the plugin.
// A response with an error status is still a response.
func callPlugin(ctx context.Context, req request, stderr io.Writer) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, req.timeout)
	defer cancel()

	args := append(slices.Clone(req.plugin[1:]), "-m", req.module, "-j", req.job)
	cmd := exec.CommandContext(ctx, req.plugin[0], args...)
	// The wrapper makes exec use a pipe. A plugin that has a terminal on any stream ignores the directories
	// in its environment and enables jobs on its own.
	cmd.Stderr = struct{ io.Writer }{stderr}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = stopTimeout
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start the plugin: %w", err)
	}

	s := &session{
		req:    req,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
	}
	response, callErr := s.call()
	timedOut := ctx.Err()

	_, _ = io.WriteString(stdin, "QUIT\n")
	_ = stdin.Close()
	_, _ = io.Copy(io.Discard, s.stdout)
	stopErr := cmd.Wait()
	switch {
	case callErr != nil && timedOut != nil:
		return nil, fmt.Errorf("%w (%w)", callErr, timedOut)
	case callErr != nil || stopErr != nil:
		return nil, errors.Join(callErr, stopErr)
	}
	return response, nil
}

type session struct {
	req       request
	stdin     io.Writer
	stdout    *bufio.Reader
	jobStatus string
}

func (s *session) call() ([]byte, error) {
	if err := s.waitForFunction(); err != nil {
		return nil, fmt.Errorf("%w; last status of job %q: %s", err, s.req.job, cmp.Or(s.jobStatus, "not announced"))
	}
	if err := s.send(callUID, strings.TrimSpace(s.req.function+" "+s.req.args)); err != nil {
		return nil, err
	}
	return s.readResult(callUID)
}

// waitForFunction starts the job when the plugin announces it and returns when the plugin publishes the Function.
func (s *session) waitForFunction() error {
	jobID := ":collector:" + s.req.module + ":" + s.req.job
	published := `FUNCTION GLOBAL "` + s.req.function + `"`
	for {
		line, err := s.readLine()
		if err != nil {
			return fmt.Errorf("wait for the Function: %w", err)
		}
		if strings.HasPrefix(line, published) {
			return nil
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		switch {
		case fields[0] == "CONFIG" && strings.HasSuffix(fields[1], jobID):
			err = s.handleJob(fields[1], fields[2], fields[3:])
		case fields[0] == "FUNCTION_RESULT_BEGIN" && fields[1] == enableUID:
			if status, _ := strconv.Atoi(fields[2]); status >= 400 {
				err = fmt.Errorf("the plugin refused to enable the job with status %d", status)
			}
		}
		if err != nil {
			return err
		}
	}
}

// handleJob enables a new job and restarts a failed one: a repeated enable does not start a failed job.
func (s *session) handleJob(configID, action string, details []string) error {
	if action == "delete" {
		return errors.New("the plugin removed the job")
	}
	if len(details) > 0 {
		s.jobStatus = details[0]
	}
	switch {
	case action == "create":
		return s.send(enableUID, "config "+configID+" enable")
	case s.jobStatus == "failed":
		time.Sleep(restartDelay)
		return s.send("restart", "config "+configID+" restart")
	}
	return nil
}

func (s *session) send(uid, command string) error {
	_, err := fmt.Fprintf(s.stdin, "FUNCTION %s %d \"%s\" 0xFFFF \"method=api,role=test\"\n",
		uid, int(s.req.timeout.Seconds()), command)
	if err != nil {
		return fmt.Errorf("send %q: %w", command, err)
	}
	return nil
}

func (s *session) readResult(uid string) ([]byte, error) {
	var body bytes.Buffer
	for found := false; ; {
		line, err := s.readLine()
		if err != nil {
			return nil, fmt.Errorf("wait for the response: %w", err)
		}
		switch {
		case !found:
			found = strings.HasPrefix(line, "FUNCTION_RESULT_BEGIN "+uid+" ")
		case strings.TrimSpace(line) == "FUNCTION_RESULT_END":
			return body.Bytes(), nil
		default:
			body.WriteString(line)
		}
	}
}

func (s *session) readLine() (string, error) {
	line, err := s.stdout.ReadString('\n')
	if errors.Is(err, io.EOF) {
		return "", errors.New("the plugin closed its output")
	}
	return line, err
}
