// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type mockClient struct {
	info map[string]string // replies by section; a missing one fails
	ping func() error

	calls  []string
	closed bool
}

func (m *mockClient) Info(_ context.Context, sections ...string) *redis.StringCmd {
	section := sections[0]
	m.calls = append(m.calls, "INFO "+section)

	reply, ok := m.info[section]
	if !ok {
		return redis.NewStringResult("", fmt.Errorf("mock INFO %s error", section))
	}
	return redis.NewStringResult(reply, nil)
}

func (m *mockClient) Ping(context.Context) *redis.StatusCmd {
	m.calls = append(m.calls, "PING")
	if m.ping != nil {
		return redis.NewStatusResult("", m.ping())
	}
	return redis.NewStatusResult("PONG", nil)
}

func (m *mockClient) SlowLogGet(ctx context.Context, num int64) *redis.SlowLogCmd {
	return redis.NewSlowLogCmd(ctx, "slowlog", "get", num)
}

func (m *mockClient) Close() error {
	m.closed = true
	return nil
}

func newMockClient(infoAll string) *mockClient {
	return &mockClient{
		info: map[string]string{"all": infoAll},
	}
}

// newMockGarnet serves the Garnet fixtures. Garnet samples its Stats and Clients sections only when configured to.
func newMockGarnet(t testing.TB) *mockClient {
	t.Helper()
	return &mockClient{
		info: map[string]string{
			"all":          readTestdata(t, "garnet/info_all.txt"),
			"keyspace":     readTestdata(t, "garnet/info_keyspace.txt"),
			"commandstats": readTestdata(t, "garnet/info_commandstats.txt"),
		},
	}
}

func newTestCollector(client *mockClient) *Collector {
	c := New()
	c.setClient(client)
	return c
}

func readTestdata(t testing.TB, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return string(data)
}
