// SPDX-License-Identifier: GPL-3.0-or-later

package deadlock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The graphs in testdata are from SQL Server 2017, 2019 and 2022 with made-up names.
func parseFile(t *testing.T, name string) Deadlock {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	deadlocks, err := Parse(string(text))
	require.NoError(t, err)
	require.Len(t, deadlocks, 1)
	return deadlocks[0]
}

type sessionSummary struct {
	id        int
	victim    bool
	held      string
	waited    string
	blockedBy []int
	behind    string
}

func summarize(d Deadlock) []sessionSummary {
	var sessions []sessionSummary
	for _, s := range d.Sessions {
		sessions = append(sessions, sessionSummary{
			id:        s.ID,
			victim:    s.Victim,
			held:      joinLocks(s.Held),
			waited:    joinLocks(s.Waited),
			blockedBy: s.BlockedBy,
			behind:    strings.Trim(fmt.Sprint(s.QueuedBehind), "[]"),
		})
	}
	return sessions
}

func joinLocks(locks []Lock) string {
	var names []string
	for _, lock := range locks {
		names = append(names, lock.String())
	}
	return strings.Join(names, ", ")
}

func TestParse_LocksOfSessions(t *testing.T) {
	tests := map[string]struct {
		file string
		want []sessionSummary
	}{
		"each session waits for the next one": {
			file: "three_sessions.xml",
			want: []sessionSummary{
				{
					id:        94,
					victim:    true,
					held:      "X key lock on shop.dbo.stock (pk_stock)",
					waited:    "S key lock on shop.dbo.orders (pk_orders)",
					blockedBy: []int{70},
				},
				{
					id:        93,
					held:      "X key lock on shop.dbo.customers (pk_customers)",
					waited:    "X key lock on shop.dbo.stock (pk_stock)",
					blockedBy: []int{94},
				},
				{
					id:        70,
					held:      "X key lock on shop.dbo.orders (pk_orders)",
					waited:    "X key lock on shop.dbo.customers (pk_customers)",
					blockedBy: []int{93},
				},
			},
		},
		"a session waits behind another one that waits": {
			file: "waiting_owner.xml",
			want: []sessionSummary{
				{
					id:        92,
					victim:    true,
					held:      "X key lock on shop.dbo.orders (pk_orders)",
					waited:    "X key lock on shop.dbo.customers (pk_customers)",
					blockedBy: []int{93},
				},
				{
					id:        94,
					waited:    "S key lock on shop.dbo.orders (pk_orders)",
					blockedBy: []int{92},
				},
				{
					id:     93,
					held:   "X key lock on shop.dbo.customers (pk_customers)",
					waited: "X key lock on shop.dbo.orders (pk_orders)",
					behind: "94",
				},
			},
		},
		"the workers of a parallel query are one session": {
			file: "parallel_query.xml",
			want: []sessionSummary{
				{
					id:        52,
					victim:    true,
					held:      "X key lock on shop.dbo.orders (ix_orders_customer)",
					waited:    "X key lock on shop.dbo.customers (pk_customers)",
					blockedBy: []int{51},
				},
				{
					id:        51,
					held:      "X key lock on shop.dbo.customers (pk_customers)",
					waited:    "S key lock on shop.dbo.orders (ix_orders_customer)",
					blockedBy: []int{52},
				},
			},
		},
		"application locks have the name that the application gave": {
			file: "application_locks.xml",
			want: []sessionSummary{
				{
					id:        51,
					victim:    true,
					held:      "X application lock on customer jane.roe",
					waited:    "X application lock on import-b",
					blockedBy: []int{52},
				},
				{
					id:        52,
					held:      "X application lock on import-b",
					waited:    "X application lock on customer jane.roe",
					blockedBy: []int{51},
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, summarize(parseFile(t, test.file)))
		})
	}
}

func TestParse_SeveralVictims(t *testing.T) {
	d := parseFile(t, "several_victims.xml")

	assert.Equal(t, 3, d.Victims())
	require.Len(t, d.Sessions, 4)
	for _, s := range d.Sessions[:3] {
		assert.True(t, s.Victim, "session %d", s.ID)
	}
	// All of them ran the same statement.
	assert.Len(t, d.Pattern(true).Sides, 1)
}

func TestParse_SessionDetails(t *testing.T) {
	d := parseFile(t, "procedures.xml")

	require.Len(t, d.Sessions, 2)
	assert.Equal(t, Session{
		ID:          93,
		Victim:      true,
		Application: "billing-job",
		Host:        "batch-02",
		Login:       "billing_app",
		Database:    "shop",
		Statement: Statement{
			Procedure: "shop.dbo.touch_order",
			Line:      1,
			Text:      "UPDATE dbo.orders SET note = N'charged' WHERE id = @orde…",
		},
		Batch: "EXEC dbo.charge_customer 201, 301, '00:00:00.300'",
		Held: []Lock{
			{Kind: "keylock", Object: "shop.dbo.customers", Index: "pk_customers", Mode: "X"},
		},
		Waited: []Lock{
			{Kind: "keylock", Object: "shop.dbo.orders", Index: "pk_orders", Mode: "X"},
		},
		Wait:             917 * time.Millisecond,
		BlockedBy:        []int{70},
		IsolationLevel:   "read committed (2)",
		Transaction:      "user_transaction",
		OpenTransactions: 2,
		LogUsed:          252,
	}, d.Sessions[0])
}

func TestParse_ParallelQueryTakesDetailsFromAnyWorker(t *testing.T) {
	d := parseFile(t, "parallel_query.xml")

	require.Len(t, d.Sessions, 2)
	assert.Equal(t, "reports", d.Sessions[1].Login) // only the first worker has it
	assert.Equal(t, 5, d.Sessions[1].Priority)
	assert.Positive(t, d.Sessions[1].Wait) // of the worker that waits for the lock
}

func processXML(id, session, worker string) string {
	return `<process id="` + id + `" spid="` + session + `" sbid="0" ecid="` + worker + `"/>`
}

func graphXML(victims, processes, resources string) string {
	return `<deadlock><victim-list>` + victims + `</victim-list><process-list>` + processes +
		`</process-list><resource-list>` + resources + `</resource-list></deadlock>`
}

func TestParse_IndependentDeadlocks(t *testing.T) {
	lock := func(object, owner, waiter string) string {
		return `<keylock objectname="` + object + `" indexname="pk" mode="X">` +
			`<owner-list><owner id="` + owner + `" mode="X"/></owner-list>` +
			`<waiter-list><waiter id="` + waiter + `" mode="X" requestType="wait"/></waiter-list></keylock>`
	}

	deadlocks, err := Parse(graphXML(
		`<victimProcess id="p1"/><victimProcess id="p4"/>`,
		processXML("p1", "51", "0")+processXML("p2", "52", "0")+
			processXML("p3", "53", "0")+processXML("p4", "54", "0"),
		lock("a", "p1", "p2")+lock("c", "p3", "p4")+lock("b", "p2", "p1")+lock("d", "p4", "p3"),
	))
	require.NoError(t, err)

	require.Len(t, deadlocks, 2)
	assert.Equal(t, []sessionSummary{
		{
			id:        51,
			victim:    true,
			held:      "X key lock on a (pk)",
			waited:    "X key lock on b (pk)",
			blockedBy: []int{52},
		},
		{
			id:        52,
			held:      "X key lock on b (pk)",
			waited:    "X key lock on a (pk)",
			blockedBy: []int{51},
		},
	}, summarize(deadlocks[0]))
	assert.Equal(t, []sessionSummary{
		{
			id:        54,
			victim:    true,
			held:      "X key lock on d (pk)",
			waited:    "X key lock on c (pk)",
			blockedBy: []int{53},
		},
		{
			id:        53,
			held:      "X key lock on c (pk)",
			waited:    "X key lock on d (pk)",
			blockedBy: []int{54},
		},
	}, summarize(deadlocks[1]))
}

func TestParse_ParallelWorkersAndIndependentGroups(t *testing.T) {
	// Process order determines group order, even when resources are listed in reverse.
	processes := processXML("a", "51", "0") + processXML("x", "52", "0") +
		processXML("y", "52", "1") + processXML("b", "53", "0") + processXML("c", "54", "0") +
		`<process id="w" spid="51" ecid="2" waittime="87" currentdbname="source" waitresource="APPLICATION: 5:0:[invoice 7]:(abc)"/>`
	resources := `<SyncPoint><owner-list><owner id="x"/></owner-list><waiter-list><waiter id="y"/></waiter-list></SyncPoint>` +
		`<exchangeEvent><owner-list><owner id="a"/></owner-list><waiter-list><waiter id="w"/></waiter-list></exchangeEvent>` +
		`<applicationlock><owner-list><owner id="c" mode="S"/><owner id="b" mode="S"/><owner id="b" mode="S"/></owner-list>` +
		`<waiter-list><waiter id="w" mode="X"/><waiter id="b" mode="X"/></waiter-list></applicationlock>`
	groups, err := Parse(graphXML(`<victimProcess id="w"/>`, processes, resources))
	require.NoError(t, err)
	require.Len(t, groups, 2)
	require.Len(t, groups[0].Sessions, 3)
	first := groups[0].Sessions[0]
	assert.True(t, first.Victim)
	assert.Equal(t, "source", first.Database)
	assert.Equal(t, 87*time.Millisecond, first.Wait)
	assert.Empty(t, first.Held)
	assert.Equal(t, []Lock{{Kind: "applicationlock", Object: "invoice 7", Mode: "X"}}, first.Waited)
	assert.Equal(t, []int{53, 54}, first.BlockedBy)
	assert.Equal(t, []int{54}, groups[0].Sessions[1].BlockedBy)
	require.Len(t, groups[1].Sessions, 1)
	assert.Equal(t, 52, groups[1].Sessions[0].ID)
	assert.Equal(t, []Lock{{Kind: "SyncPoint"}}, groups[1].Sessions[0].Waited)
}

func TestParse_Resources(t *testing.T) {
	twoSessions := processXML("p1", "51", "0") + processXML("p2", "52", "0")

	tests := map[string]struct {
		processes string
		resources string
		want      []sessionSummary
	}{
		"both convert a lock that they hold": {
			processes: twoSessions,
			resources: `<keylock objectname="stock" indexname="pk" mode="S"><owner-list>` +
				`<owner id="p1" mode="S"/><owner id="p1" mode="X" requestType="convert"/>` +
				`<owner id="p2" mode="S"/><owner id="p2" mode="X" requestType="convert"/></owner-list><waiter-list>` +
				`<waiter id="p1" mode="X" requestType="convert"/><waiter id="p2" mode="X" requestType="convert"/>` +
				`</waiter-list></keylock>`,
			want: []sessionSummary{
				{
					id:        51,
					held:      "S key lock on stock (pk)",
					waited:    "X key lock on stock (pk)",
					blockedBy: []int{52},
				},
				{
					id:        52,
					held:      "S key lock on stock (pk)",
					waited:    "X key lock on stock (pk)",
					blockedBy: []int{51},
				},
			},
		},
		"a reader waits behind a session that converts the lock it holds": {
			processes: twoSessions,
			resources: `<keylock objectname="orders" indexname="pk" mode="S"><owner-list>` +
				`<owner id="p1" mode="S"/><owner id="p1" mode="X" requestType="convert"/></owner-list>` +
				`<waiter-list><waiter id="p2" mode="S" requestType="wait"/></waiter-list></keylock>`,
			want: []sessionSummary{
				{
					id:   51,
					held: "S key lock on orders (pk)",
				},
				{
					id:        52,
					waited:    "S key lock on orders (pk)",
					blockedBy: []int{51},
				},
			},
		},
		"a holder of one resource waits before the session for another one": {
			processes: twoSessions + processXML("p3", "52", "1"),
			resources: `<keylock objectname="a" mode="X"><owner-list><owner id="p1" mode="S" requestType="wait"/></owner-list>` +
				`<waiter-list><waiter id="p2" mode="X" requestType="wait"/></waiter-list></keylock>` +
				`<keylock objectname="b" mode="X"><owner-list><owner id="p1" mode="X"/></owner-list>` +
				`<waiter-list><waiter id="p3" mode="X" requestType="wait"/></waiter-list></keylock>`,
			want: []sessionSummary{
				{
					id:   51,
					held: "X key lock on b",
				},
				{
					id:        52,
					waited:    "X key lock on a, X key lock on b",
					blockedBy: []int{51},
				},
			},
		},
		"optimized locking names the row below the transaction": {
			processes: twoSessions,
			resources: `<xactlock xdesIdLow="2" xdesIdHigh="0" dbid="5" id="lock1" mode="X"><UnderlyingResource>` +
				`<keylock hobtid="7" dbid="5" objectname="t2" indexname="pk_t2"/></UnderlyingResource>` +
				`<owner-list><owner id="p1" mode="X"/></owner-list>` +
				`<waiter-list><waiter id="p2" mode="S" requestType="wait"/></waiter-list></xactlock>`,
			want: []sessionSummary{
				{
					id:   51,
					held: "X xact lock on t2 (pk_t2)",
				},
				{
					id:        52,
					waited:    "S xact lock on t2 (pk_t2)",
					blockedBy: []int{51},
				},
			},
		},
		"the workers of one query wait for each other": {
			processes: processXML("p1", "51", "0") + processXML("p2", "51", "1"),
			resources: `<exchangeEvent id="e1"><owner-list><owner id="p1"/></owner-list>` +
				`<waiter-list><waiter id="p2"/></waiter-list></exchangeEvent>`,
			want: []sessionSummary{
				{
					id:     51,
					held:   "data exchange between parallel workers",
					waited: "data exchange between parallel workers",
				},
			},
		},
		"a lock whose owner is not named": {
			processes: twoSessions,
			resources: `<keylock objectname="a" mode="X"><owner-list><owner id="p1" mode="X"/></owner-list>` +
				`<waiter-list><waiter id="p2" mode="S" requestType="wait"/></waiter-list></keylock>` +
				`<keylock objectname="b" mode="X"><owner-list/>` +
				`<waiter-list><waiter id="p1" mode="S" requestType="wait"/></waiter-list></keylock>`,
			want: []sessionSummary{
				{
					id:     51,
					held:   "X key lock on a",
					waited: "S key lock on b",
				},
				{
					id:        52,
					waited:    "S key lock on a",
					blockedBy: []int{51},
				},
			},
		},
		"no resources": {
			processes: twoSessions,
			want: []sessionSummary{
				{
					id: 51,
				},
				{
					id: 52,
				},
			},
		},
		"a process that is not in the list": {
			processes: twoSessions,
			resources: `<ridlock objectname="log" mode="X"><owner-list><owner id="p1" mode="X"/><owner id="p9" mode="X"/>` +
				`</owner-list><waiter-list><waiter id="p2" mode="U" requestType="wait"/></waiter-list></ridlock>`,
			want: []sessionSummary{
				{
					id:   51,
					held: "X row lock on log",
				},
				{
					id:        52,
					waited:    "U row lock on log",
					blockedBy: []int{51},
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deadlocks, err := Parse(graphXML("", test.processes, test.resources))
			require.NoError(t, err)
			require.Len(t, deadlocks, 1)
			assert.Equal(t, test.want, summarize(deadlocks[0]))
		})
	}
}

func TestParse_KeepsLineEndsThatOffsetsCount(t *testing.T) {
	const batch = "BEGIN TRAN\r\nUPDATE a SET v = 1\r\nUPDATE b SET v = 2\r\nCOMMIT"
	start := 2 * strings.Index(batch, "UPDATE b")
	process := fmt.Sprintf(
		`<process id="p1" spid="51" ecid="0"><executionStack><frame procname="adhoc" line="3" stmtstart="%d" stmtend="%d">`+
			"\r\nunknown    </frame></executionStack><inputbuf>\r\n%s   </inputbuf></process>",
		start,
		start+2*len("UPDATE b SET v = 2")-2,
		batch,
	)

	deadlocks, err := Parse(graphXML("", process, ""))

	require.NoError(t, err)
	require.Len(t, deadlocks, 1)
	assert.Equal(t, "UPDATE b SET v = 2", deadlocks[0].Sessions[0].Statement.Text)
	assert.Equal(t, batch, deadlocks[0].Sessions[0].Batch)
}

func TestParse_UnidentifiedStatementKeepsBatch(t *testing.T) {
	const batch = "SELECT 1; UPDATE dbo.orders SET v = 2"
	text := graphXML("", `<process id="p1" spid="51"><inputbuf>`+batch+`</inputbuf></process>`, "")
	parsed, err := Parse(text)
	require.NoError(t, err)
	require.Len(t, parsed, 1)
	require.Len(t, parsed[0].Sessions, 1)
	s := parsed[0].Sessions[0]
	assert.Equal(t, batch, s.Batch)
	assert.Empty(t, s.Statement)
	assert.Empty(t, parsed[0].Pattern(true))
}

func TestParse_Errors(t *testing.T) {
	tests := map[string]string{
		"not XML":      `<deadlock><process-list>`,
		"no processes": `<deadlock><victim-list/><process-list/></deadlock>`,
	}

	for name, text := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(text)
			assert.Error(t, err)
		})
	}
}
