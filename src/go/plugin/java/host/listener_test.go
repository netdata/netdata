// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

func TestListenerSharesConnectionsBetweenAccounts(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer inner.Close()
	var account uint32
	var refusal error
	lookup := func(*net.TCPConn) (uint32, error) { return account, refusal }
	limits := map[uint32]int{1001: maxAccountConns, 1002: maxAccountConns, 1003: 3}
	var crowded []uint32
	listener := newAccountListener(inner, lookup,
		func(account uint32, _ int) int { return limits[account] },
		func(account uint32) { crowded = append(crowded, account) })

	// connect returns the accepted connection, or nil for a refused one.
	connect := func() net.Conn {
		t.Helper()
		client, err := net.Dial("tcp4", inner.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		conn, err := inner.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return listener.admit(conn)
	}
	fill := func(count int) (conns []net.Conn) {
		t.Helper()
		for range count {
			conn := connect()
			require.NotNil(t, conn)
			conns = append(conns, conn)
		}
		return conns
	}
	account = 2000
	require.Nil(t, connect(), "only accounts with an exporting JVM need the receiver")
	account = 1003
	third := fill(3)
	require.Nil(t, connect(), "more connections than JVMs")
	require.Empty(t, crowded, "the receiver has room")
	require.NoError(t, third[0].Close())
	account = 1001
	first := fill(maxAccountConns)
	require.Nil(t, connect(), "one account must leave room for others")
	account = 1002
	fill(maxReceiverConns - maxAccountConns - 2)
	require.Nil(t, connect())
	account = 1003
	require.Nil(t, connect())
	require.Equal(t, []uint32{1001, 1002, 1003}, crowded)

	// Closing twice must release only one place.
	require.NoError(t, first[0].Close())
	_ = first[0].Close()
	fill(1)
	require.Nil(t, connect())
	require.NoError(t, first[1].Close())
	refusal = errors.New("no owner")
	require.Nil(t, connect())
	assert.Equal(t, maxReceiverConns-1, listener.total)
}

// Many accounts together must not take the places of the exporting JVMs. No list has
// run yet.
func TestGateCountsJVMsWithTheAgent(t *testing.T) {
	f, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	enroll(h, applicationOf("never.jar"), LoadNever)
	const (
		started = fakehost.Account + 1 + iota
		both
		neither
		noJob
		neverCollects
		refused
		exited
		hidden
		namespaced
	)
	add := func(account uint32, jar string, agent func(jvm.Process)) {
		p := fakeproc.JVM(fakeproc.PID+int(account), account, jar)
		f.Proc.Add(p)
		if agent != nil {
			agent(p)
		}
	}
	threads := func(name string) func(jvm.Process) {
		return func(p jvm.Process) { f.Proc.StartThread(p.PID, name) }
	}
	mark := func(p jvm.Process) { f.Mark(p.ID) }
	f.Mark(f.JVM.ID)
	add(started, fakehost.JAR, threads(jvm.AgentThread))
	add(both, fakehost.JAR, func(p jvm.Process) { f.Load(p.ID) })
	add(neither, fakehost.JAR, nil)
	add(noJob, "orders.jar", threads(jvm.AgentThread))
	add(neverCollects, "never.jar", threads(jvm.AgentThread))
	add(refused, fakehost.JAR, threads("netdata-options"))
	// One account can own the processes of many IDs in a user namespace.
	add(namespaced, fakehost.JAR, func(p jvm.Process) {
		f.Proc.StartAgent(p.PID)
		f.Proc.WriteOf(p.PID, "uid_map", "0 100000 65536\n")
	})
	add(exited, fakehost.JAR, func(p jvm.Process) { mark(p); f.Proc.Remove(p.PID) })
	// Still running, but no longer in the list.
	add(hidden, fakehost.JAR, func(p jvm.Process) { mark(p); f.Proc.WriteOf(p.PID, "comm", "renamed\n") })
	want := map[uint32]int{fakehost.Account: 1, started: 1, both: 1, hidden: 1}
	count, err := h.countAgents()
	require.NoError(t, err)
	assert.Equal(t, want, count)

	f.Proc.Remove(1)
	delete(want, started)
	count, err = h.countAgents()
	require.ErrorIs(t, err, jvm.ErrHidden)
	assert.Equal(t, want, count, "without a list")
	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	count, err = h.countAgents()
	require.Error(t, err)
	assert.Equal(t, map[uint32]int{started: 1, both: 1}, count, "unreadable markers")
}

// Any account can run thousands of processes that look like JVMs. The JVMs here have
// started with the launch option, so nothing but the count speaks for them.
func TestGateCountsDespiteProcessesOfOthers(t *testing.T) {
	const hostile = fakehost.Account + 1
	f, h := newHost(t)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	enroll(h, checkout, LoadStartup)
	f.Proc.StartAgent(f.JVM.PID)
	early := &gate{host: h}
	require.Equal(t, 1+spareConns, early.limit(fakehost.Account, 1))
	for i := range 2049 {
		f.Proc.Add(fakeproc.JVM(1000+i, hostile, "orders.jar"))
	}
	_, err := jvm.List(t.Context(), f.Proc.Dir)
	require.ErrorIs(t, err, jvm.ErrTooMany)
	_, err = h.countAgents()
	require.NoError(t, err, "a limit would make the result depend on the order of the processes")

	require.Equal(t, 1+spareConns, (&gate{host: h}).limit(fakehost.Account, 1), "the first count of this run")
	now = now.Add(h.sys.Interval)
	require.Equal(t, 1+spareConns, early.limit(fakehost.Account, 1))
	require.Zero(t, early.limit(hostile, 1))
}

func TestGateKeepsTheCountWhenItCannotCount(t *testing.T) {
	f, h := newHost(t)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	enroll(h, checkout, LoadStartup)
	f.Proc.StartAgent(f.JVM.PID)
	load := func(pid int) {
		loaded := fakeproc.JVM(pid, fakehost.Account+1, fakehost.JAR)
		f.Proc.Add(loaded)
		f.Load(loaded.ID)
	}
	load(fakeproc.PID + 1)
	g := &gate{host: h}
	require.Equal(t, 1+spareConns, g.limit(fakehost.Account, 1))
	require.Equal(t, 1+spareConns, g.limit(fakehost.Account+1, 1))

	f.Proc.Remove(1)
	load(fakeproc.PID + 2)
	now = now.Add(h.sys.Interval)
	require.Equal(t, 1+spareConns, g.limit(fakehost.Account, 1))
	require.Equal(t, 2+spareConns, g.limit(fakehost.Account+1, 1), "a marker is enough")

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	f.Proc.Remove(f.JVM.PID)
	now = now.Add(h.sys.Interval)
	require.Zero(t, g.limit(fakehost.Account, 1), "the next count is complete")
}

func TestGateStopsAtTheLimitOfAnAccount(t *testing.T) {
	f, h := newHost(t)
	enroll(h, checkout, LoadStartup)
	f.Proc.Remove(f.JVM.PID)
	for i := range maxAccountConns + 1 {
		p := fakeproc.JVM(fakeproc.PID+i, fakehost.Account, fakehost.JAR)
		f.Proc.Add(p)
		f.Proc.StartAgent(p.PID)
	}
	count, err := h.countAgents()
	require.NoError(t, err)
	require.Equal(t, map[uint32]int{fakehost.Account: maxAccountConns}, count)
}

func TestGateCountsAgainWhenItMustAndMay(t *testing.T) {
	f, h := newHost(t)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	enroll(h, checkout, LoadRuntime)
	g := &gate{host: h}
	require.Zero(t, g.limit(fakehost.Account, 1))
	f.Proc.StartAgent(f.JVM.PID)
	require.Zero(t, g.limit(fakehost.Account, 1), "strangers must not cause a list per connection")
	now = now.Add(time.Second)
	require.Equal(t, 1+spareConns, g.limit(fakehost.Account, 1), "a JVM that has just started")

	// More replicas start.
	next := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(next)
	f.Proc.StartAgent(next.PID)
	now = now.Add(time.Second)
	require.Equal(t, 1+spareConns, g.limit(fakehost.Account, 1+spareConns), "still enough")
	require.Equal(t, 2+spareConns, g.limit(fakehost.Account, 2+spareConns))

	f.Proc.Remove(f.JVM.PID)
	f.Proc.Remove(next.PID)
	now = now.Add(h.sys.Interval - time.Second)
	require.Equal(t, 2+spareConns, g.limit(fakehost.Account, 1))
	now = now.Add(time.Second)
	require.Zero(t, g.limit(fakehost.Account, 1), "the count is too old")

	g.jvms = map[uint32]int{fakehost.Account: 1000}
	require.Equal(t, maxAccountConns, g.limit(fakehost.Account, 1))
	now = now.Add(time.Second)
	require.Equal(t, maxAccountConns, g.limit(fakehost.Account, maxAccountConns+1), "a count cannot raise the limit")
}

func TestSlowWorkOfClientsIsPaused(t *testing.T) {
	var p pause
	require.True(t, p.over(exportTime))
	p.start(exportTime, exportTime.Add(time.Millisecond))
	require.False(t, p.over(exportTime.Add(time.Second)))
	require.True(t, p.over(exportTime.Add(time.Second+time.Millisecond)))
	p.start(exportTime, exportTime.Add(time.Second))
	require.False(t, p.over(exportTime.Add(10*time.Second-1)))
	require.True(t, p.over(exportTime.Add(10*time.Second)))
}

// Without a connection a JVM has no other way to say why its data is missing.
func TestFunctionExplainsMissingConnections(t *testing.T) {
	f, h := newHost(t)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	enroll(h, checkout, LoadRuntime)
	f.Load(f.JVM.ID)
	h.refresh(t.Context())
	detail := func() string { return applications(t, h)[0].Detail }
	require.Equal(t, detailNoData, detail())
	h.noteRefusedConnection(fakehost.Account + 1)
	require.Equal(t, detailNoData, detail())
	h.noteRefusedConnection(fakehost.Account)
	require.Equal(t, detailCrowded, detail())

	body := fakehost.EncodeExport(t, readExport(t))
	require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	require.Empty(t, detail(), "the JVM has a connection")
	now = now.Add(h.sys.Interval)
	require.Equal(t, detailCrowded, detail())
	now = now.Add(1)
	require.Equal(t, detailNoFreshData, detail())
	h.noteRefusedConnection(fakehost.Account)
	require.Len(t, h.crowded, 1)
}

func TestRunClosesConnectionsOfOtherAccounts(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	f.Account = fakehost.Account + 1
	register(t, h, checkout, LoadRuntime)
	conn, err := net.Dial("tcp4", f.Address())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	reply, err := io.ReadAll(conn)
	assert.Empty(t, reply, "the server must not see the request")
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestListenerClosesRefusedConnections(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	refusals := []error{errors.New("no owner"), nil}
	listener := newAccountListener(inner, func(*net.TCPConn) (uint32, error) {
		err := refusals[0]
		refusals = refusals[1:]
		return fakehost.Account, err
	}, func(uint32, int) int { return 1 }, func(uint32) {})
	defer listener.Close()
	var clients []net.Conn
	for range refusals {
		client, err := net.Dial("tcp4", inner.Addr().String())
		require.NoError(t, err)
		defer client.Close()
		clients = append(clients, client)
	}
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, clients[1].LocalAddr().String(), conn.RemoteAddr().String())
	require.NoError(t, clients[0].SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = clients[0].Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}
