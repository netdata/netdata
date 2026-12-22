// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvidia_smi

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/streamexec/streamexectest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain doubles as the fake nvidia-smi; see streamexectest.
func TestMain(m *testing.M) {
	streamexectest.RunIfFake()
	os.Exit(m.Run())
}

func TestOneShotExec(t *testing.T) {
	fake := streamexectest.NewFake(t)
	c := New()
	c.LoopMode = false
	smi, err := newSMIExec(fake.Binary, c.Config, nil)
	require.NoError(t, err)
	c.smi = smi

	done := goCheck(c)
	conn := fake.Accept(t)
	assert.Equal(t, []string{"-q", "-x"}, conn.Args)
	sendSample(t, conn, dataXMLRTX3060)
	conn.Exit(t, 0)
	require.NoError(t, waitResult(t, done))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- c.Collect(ctx) }()
	conn = fake.Accept(t)
	cancel()
	require.ErrorIs(t, waitResult(t, result), context.Canceled)
	conn.WaitExited(t)
}

// goCheck runs Check in the background, since it waits for the first sample.
func goCheck(collr *Collector) <-chan error {
	done := make(chan error, 1)
	go func() { done <- collr.Check(context.Background()) }()
	return done
}

func waitResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("operation did not return")
		return nil
	}
}

// sendSample makes the fake print data as nvidia-smi's loop does: every line terminated, including the last.
func sendSample(t *testing.T, conn *streamexectest.Conn, data []byte) {
	t.Helper()
	conn.Raw(t, strings.TrimSuffix(string(data), "\n")+"\n")
}
