// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// The labels are part of the chart IDs. Another value after an update of Netdata would end
// the charts of every JVM.
func TestJVMLabels(t *testing.T) {
	const (
		checkout = "/system.slice/checkout.service"
		orders1  = `/system.slice/system-orders.slice/orders@8081.service`
		orders2  = `/system.slice/system-orders.slice/orders@8082.service`
		escaped  = `/system.slice/web\x2dshop:1.service`
		session  = "/user.slice/user-1.slice/session-1.scope"
	)
	long := "/system.slice/" + strings.Repeat("a", 200) + ".service"
	type running map[int]string // the group by process
	for name, test := range map[string]struct {
		lists []running
		want  []map[int]string
	}{
		"restart of a service": {
			lists: []running{{1: checkout}, {2: checkout}},
			want:  []map[int]string{{1: "checkout-5030d0f5"}, {2: "checkout-5030d0f5"}},
		},
		"stopped for a while": {
			lists: []running{{1: checkout}, {}, {2: checkout}},
			want:  []map[int]string{{1: "checkout-5030d0f5"}, {}, {2: "checkout-5030d0f5"}},
		},
		"the next JVM starts before the first one ends": {
			lists: []running{{1: checkout}, {1: checkout, 2: checkout}, {2: checkout}, {3: checkout}},
			want: []map[int]string{
				{1: "checkout-5030d0f5"},
				{1: "checkout-5030d0f5", 2: "checkout-8388610-3137c223"},
				{2: "checkout-8388610-3137c223"},
				{3: "checkout-5030d0f5"},
			},
		},
		"two JVMs in one service": {
			lists: []running{{1: checkout, 2: checkout}, {1: checkout}, {1: checkout, 3: checkout}},
			want: []map[int]string{
				{1: "checkout-8388609-75c60700", 2: "checkout-8388610-3137c223"},
				{1: "checkout-8388609-75c60700"},
				{1: "checkout-8388609-75c60700", 3: "checkout-8388611-f7f9a867"},
			},
		},
		"instances of a template": {
			lists: []running{{1: orders1, 2: orders2}, {3: orders1, 4: orders2}},
			want: []map[int]string{
				{1: "orders_8081-666b57a1", 2: "orders_8082-b278c6be"},
				{3: "orders_8081-666b57a1", 4: "orders_8082-b278c6be"},
			},
		},
		"outside a service": {
			lists: []running{{1: session}, {2: session}},
			want:  []map[int]string{{1: "checkout-8388609-88ed9d18"}, {2: "checkout-8388610-9bdb633b"}},
		},
		"a JVM moves to another service": {
			lists: []running{{1: orders1}, {1: orders2}, {1: orders2, 2: orders1}},
			want: []map[int]string{
				{1: "orders_8081-666b57a1"},
				{1: "orders_8081-666b57a1"},
				{1: "orders_8081-666b57a1", 2: "orders_8081-8388610-baa0b5ec"},
			},
		},
		"characters that the dashboard refuses": {
			lists: []running{{1: escaped}},
			want:  []map[int]string{{1: "web_x2dshop_1-8ff45b9e"}},
		},
		"long name": {
			lists: []running{{1: long}},
			want:  []map[int]string{{1: strings.Repeat("a", 64) + "-59ee7914"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			f.Proc.Remove(f.JVM.PID)
			f.Proc.AddAccount(fakehost.Account, "shop")
			var before running
			for i, list := range test.lists {
				for n := range before {
					if list[n] == "" {
						f.Proc.Remove(fakeproc.PID + n)
					}
				}
				before = list
				for n, group := range list {
					if h.targets[fakeproc.JVM(fakeproc.PID+n, fakehost.Account, fakehost.JAR).ID] == nil {
						f.Proc.Add(fakeproc.JVM(fakeproc.PID+n, fakehost.Account, fakehost.JAR))
					}
					f.Proc.WriteOf(fakeproc.PID+n, "cgroup", "0::"+group+"\n")
				}
				h.refresh(t.Context())
				got := make(map[int]string)
				for _, row := range applications(t, h) {
					got[row.PID-fakeproc.PID] = row.JVM
				}
				assert.Equal(t, test.want[i], got, i)
			}
		})
	}
}

// An export can come before the list that tells which charts the JVM has.
func TestNextJVMOfAServiceContinuesItsCharts(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	now := exportTime
	h.sys.Now = func() time.Time { return now }
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	body := fakehost.EncodeExport(t, readExport(t))
	require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	first := reg.Collect().Exports
	require.Len(t, first, 1)
	assert.Equal(t, Export{
		Application: first[0].Application,
		JVM:         serviceLabel(f.JVM),
		Service:     "checkout.service",
	}, first[0])
	charts := []string{"java.http_requests"}
	reg.SetCharts(map[string][]string{fakehost.Instance: charts})
	assert.Equal(t, charts, applications(t, h)[0].Charts)

	f.Proc.Remove(f.JVM.PID)
	next := fakeproc.JVM(f.JVM.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(next)
	f.Proc.StartAgent(next.PID)
	require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, next.ID.String(), body).Code)
	assert.Equal(t, Sample{JVMs: &JVMs{Collecting: 1}}, reg.Collect(), "the list still has the first JVM")

	h.refresh(t.Context())
	sample := reg.Collect()
	assert.Equal(t, []string{fakehost.Instance}, sample.Ended)
	require.Len(t, sample.Exports, 1)
	assert.Equal(t, next.ID.String(), sample.Exports[0].Instance)
	assert.Equal(t, first[0].JVM, sample.Exports[0].JVM)
	assert.True(t, sample.Exports[0].HTTPBoundary)
	assert.Empty(t, applications(t, h)[0].Charts, "its charts are not written yet")
}

// The first JVM proves its agent during the list that misses it. It must not stay beside
// the next one, because both would write the same charts.
func TestExitedJVMDoesNotKeepItsCharts(t *testing.T) {
	f, h := newHost(t)
	h.sys.Now = func() time.Time { return exportTime }
	reg := enroll(h, checkout, LoadStartup)
	h.refresh(t.Context())
	require.False(t, reg.ingress.Admitted(fakehost.Instance), "it has no agent yet")
	f.Proc.StartAgent(f.JVM.PID)
	body := fakehost.EncodeExport(t, readExport(t))
	require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	require.True(t, reg.ingress.Admitted(fakehost.Instance))
	next := fakeproc.JVM(f.JVM.PID+1, fakehost.Account, fakehost.JAR)
	h.commit([]*target{{
		Process: next,
		agent:   jvm.Agent{Running: true},
	}}, nil, nil)
	assert.Equal(t, []string{next.ID.String()}, reg.ingress.Instances())
	assert.Equal(t, serviceLabel(f.JVM), h.targets[next.ID].label)
}

// Reading /proc takes a while, and a service can restart meanwhile.
func TestListOmitsAJVMThatHasExitedMeanwhile(t *testing.T) {
	f, h := newHost(t)
	replaced, next := f.JVM, fakeproc.JVM(f.JVM.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(next)
	dir, err := os.Open(f.Proc.Dir)
	require.NoError(t, err)
	defer dir.Close()
	entries, err := dir.Readdirnames(-1)
	require.NoError(t, err)
	position := func(p jvm.Process) int { return slices.Index(entries, strconv.Itoa(p.PID)) }
	if position(next) < position(replaced) {
		replaced, next = next, replaced
	}
	// The context is checked before each entry.
	checks := 0
	listed, err := h.List(&interruptedContext{
		Context: t.Context(),
		interrupt: func() {
			if checks++; checks == position(replaced)+2 {
				f.Proc.Remove(replaced.PID)
			}
		},
	})
	require.NoError(t, err)
	require.Equal(t, []jvm.Process{next}, listed)
}

// The dashboard opens charts only for such labels.
func TestLabelsSuitTheDashboard(t *testing.T) {
	valid := regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
	for _, unit := range []string{"", ".service", "ä/ü\x00.service", strings.Repeat("ä", 200) + ".service"} {
		p := fakeproc.JVM(fakeproc.PID, fakehost.Account, "订单.jar")
		p.RunningUnit = unit
		assert.Regexp(t, valid, serviceLabel(p))
		assert.Regexp(t, valid, processLabel(p))
	}
}
