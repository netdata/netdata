// SPDX-License-Identifier: GPL-3.0-or-later

package secretresolver

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type resolverResult struct {
	resolved any
	err      error
}

// TestResolverCommandHelper makes the test binary a secret command; the role and its argument follow "--".
func TestResolverCommandHelper(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 || len(os.Args) < sep+2 {
		return
	}
	switch os.Args[sep+1] {
	case "descendant":
		time.Sleep(30 * time.Second)
	case "parent":
		if len(os.Args) < sep+3 {
			os.Exit(2)
		}
		child := exec.Command(os.Args[0], "-test.run=TestResolverCommandHelper", "--", "descendant")
		// The descendant holds the command's output, as a shell's background job does.
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			os.Exit(3)
		}
		pids := fmt.Sprintf("%d %d\n", os.Getpid(), child.Process.Pid)
		if err := os.WriteFile(os.Args[sep+2], []byte(pids), 0o600); err != nil {
			os.Exit(4)
		}
		_ = child.Wait()
	}
	os.Exit(0)
}

func TestDefaultAtomicResolverCancellationEndsCommandProcessTree(t *testing.T) {
	useTestLocalHelper(t)
	self, err := os.Executable()
	require.NoError(t, err)
	pidFile := filepath.Join(t.TempDir(), "resolver-pids")
	command := self + " -test.run=TestResolverCommandHelper -- parent " + pidFile
	if len(strings.Fields(command)) != 5 {
		t.Skip("a secret command cannot have whitespace in its paths")
	}

	resolver, err := NewDefaultAtomicResolver()
	require.NoError(t, err)
	input := map[string]any{
		"secret": "${cmd:" + command + "}",
	}
	resolveCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan resolverResult, 1)
	go func() {
		resolved, err := resolver.Resolve(resolveCtx, input, nil)
		result <- resolverResult{resolved: resolved, err: err}
	}()

	var pidData []byte
	require.Eventually(t, func() bool {
		pidData, err = os.ReadFile(pidFile)
		return err == nil && bytes.HasSuffix(pidData, []byte("\n"))
	}, 5*time.Second, 10*time.Millisecond)

	cancel()
	var outcome resolverResult
	select {
	case outcome = <-result:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "resolver did not stop after cancellation")
	}
	require.Error(t, outcome.err)
	require.Nil(t, outcome.resolved)
	require.Equal(t, "${cmd:"+command+"}", input["secret"])

	fields := strings.Fields(string(pidData))
	require.Len(t, fields, 2)
	pids := make([]int, len(fields))
	for index, field := range fields {
		pid, err := strconv.Atoi(field)
		require.NoError(t, err)
		require.Positive(t, pid)
		pids[index] = pid
	}
	require.Eventually(t, func() bool {
		for _, pid := range pids {
			if !resolverProcessGone(pid) {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
}
