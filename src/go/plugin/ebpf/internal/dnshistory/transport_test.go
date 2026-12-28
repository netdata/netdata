// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"net"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// LaunchTestOwner uses both production channels, leases, real journals and
// bootstrap inputs. Only the OS process and its credential check are replaced.
func LaunchTestOwner(t *testing.T, s *Store, serve QueryServer) {
	t.Helper()
	require.True(t, s.isolated)
	root := t.TempDir()
	s.dir = filepath.Join(root, Namespace, Owner)
	s.boot.Dir = s.dir
	s.boot.State = root
	s.boot.Host.StateDir = filepath.Join(root, "host")
	s.boot.Host.HostFilesystemPrefix = ""
	s.launch = func(ctx context.Context) (*companion, error) {
		record, owner := net.Pipe()
		query, reader := net.Pipe()
		done := make(chan error, 1)
		go func() {
			defer owner.Close()
			defer reader.Close()
			done <- serveOwner(owner, reader, serve, func(bootstrap) bool { return true })
		}()
		return &companion{record: record, query: query, wait: func() error { return <-done }}, nil
	}
}
