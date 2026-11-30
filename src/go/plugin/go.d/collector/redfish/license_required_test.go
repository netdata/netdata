// SPDX-License-Identifier: GPL-3.0-or-later

package redfish

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/redfish/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The OEM message ID comes from issue #25085. All resources and message text are synthetic.
const licenseErrorBody = `{"error":{"code":"Base.1.10.GeneralError","@Message.ExtendedInfo":[{"MessageId":"SMC.1.0.OemLicenseNotPassed","Message":"private diagnostic detail"}]}}`

func TestCollectionMemberLicenseRequired(t *testing.T) {
	const root = "/redfish/v1/"
	const systems = root + "Systems"
	const system = systems + "/1"
	const systemLink = systems + "/Primary"
	const storage = system + "/Storage"
	const gated = storage + "/NVMe"
	const gatedLink = storage + "/Primary"
	const serviceStorage = root + "Storage"
	const sibling = storage + "/Other"
	const volumes = gated + "/Volumes"
	const volume = volumes + "/1"

	docs := map[string]map[string]any{
		root:    testutil.Resource(root, "ServiceRoot", "Service", map[string]any{"RedfishVersion": "1.20.0", "Systems": testutil.Link(systems), "Storage": testutil.Link(serviceStorage)}),
		systems: testutil.Collection(systems, "ComputerSystem", systemLink),
		system:  testutil.Resource(system, "ComputerSystem", "System", map[string]any{"Storage": testutil.Link(storage)}),
		storage: testutil.Collection(storage, "Storage", gatedLink, sibling),
		gated:   testutil.Resource(gated, "Storage", "Licensed storage", map[string]any{"Volumes": testutil.Link(volumes)}),
		sibling: testutil.Resource(sibling, "Storage", "Other storage", nil),
		volumes: testutil.Collection(volumes, "Volume", volume),
		volume:  testutil.Resource(volume, "Volume", "Volume", map[string]any{"RemainingCapacityPercent": 37}),
	}
	type refusals struct {
		licensed      string
		broken        string
		sharedStorage bool
	}
	var active atomic.Value
	active.Store(refusals{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failed := active.Load().(refusals)
		switch r.URL.Path {
		case systemLink:
			http.Redirect(w, r, system, http.StatusPermanentRedirect)
		case gatedLink:
			http.Redirect(w, r, gated, http.StatusPermanentRedirect)
		case failed.licensed:
			http.Error(w, licenseErrorBody, http.StatusForbidden)
		case failed.broken:
			http.Error(w, `{"error":{"@Message.ExtendedInfo":[{"MessageId":"Base.1.0.InsufficientPrivilege"}]}}`, http.StatusForbidden)
		case serviceStorage:
			var members []string
			if failed.sharedStorage {
				members = append(members, gatedLink)
			}
			testutil.WriteJSON(w, testutil.Collection(serviceStorage, "Storage", members...))
		default:
			if doc := docs[r.URL.Path]; doc != nil {
				testutil.WriteJSON(w, doc)
			} else {
				http.NotFound(w, r)
			}
		}
	}))
	t.Cleanup(server.Close)
	c := newFunctionCollector(t, server.URL)
	var logs bytes.Buffer
	c.Logger = logger.NewWithWriter(&logs)
	labels := metrix.Labels{"endpoint_key": c.endpointKey}
	for _, step := range []struct {
		name string
		refusals
		status, gatedAvailability, volumeAvailability string
		denied, unreadable                            int
	}{
		{"first poll with license refusal", refusals{licensed: gated}, "success", "License required", "", 1, 0},
		{"all readable", refusals{}, "success", "Available", "Available", 0, 0},
		{"storage member", refusals{licensed: gated}, "success", "License required", "Unknown", 1, 0},
		{"mixed member failures", refusals{licensed: gated, broken: sibling}, "partial", "License required", "Unknown", 1, 1},
		{"base member", refusals{licensed: system}, "success", "Unknown", "Unknown", 1, 0},
		{"collection page", refusals{licensed: storage}, "partial", "Unknown", "Unknown", 0, 0},
		{"license restored", refusals{sharedStorage: true}, "success", "Available", "Available", 0, 0},
		{"one listing fails for a shared member", refusals{licensed: gated, broken: serviceStorage}, "partial", "License required", "Unknown", 1, 0},
	} {
		t.Run(step.name, func(t *testing.T) {
			active.Store(step.refusals)
			logs.Reset()
			collectFunctionCycle(t, c)
			reader := c.MetricStore().Read()
			status, ok := reader.StateSet("collection_status", labels)
			require.True(t, ok)
			assert.True(t, status.States[step.status], "%v", status.States)
			discovered := 5
			if step.volumeAvailability == "" {
				discovered-- // The denied member has never advertised its children.
			}
			for name, want := range map[string]int{"discovered": discovered, "license_required": step.denied, "unreadable": step.unreadable} {
				value, ok := reader.Value("collection_resources_"+name, labels)
				assert.True(t, ok, name)
				assert.EqualValues(t, want, value, name)
			}
			response := c.funcRouter.Handle(t.Context(), "hardware", nil)
			rows := functionRows(t, response)
			assert.Equal(t, step.gatedAvailability, functionRowByURI(t, rows, gated)["Data availability"])
			assert.Len(t, rows, discovered-1) // The service root has no hardware row.
			if step.volumeAvailability != "" {
				assert.Equal(t, step.volumeAvailability, functionRowByURI(t, rows, volume)["Data availability"])
			}
			if step.gatedAvailability == "License required" {
				licenseFailures, ok := reader.Value("collection_failures_license_required", labels)
				require.True(t, ok)
				assert.EqualValues(t, 1, licenseFailures)
				key := functionRowByURI(t, rows, gated)["Key"]
				var enabled []string
				flat := c.MetricStore().Read(metrix.ReadFlatten())
				flat.ForEachByName("storage_acquisition_state", func(labels metrix.LabelView, value metrix.SampleValue) {
					if id, _ := labels.Get("resource_key"); id == key && value != 0 {
						state, _ := labels.Get("storage_acquisition_state")
						enabled = append(enabled, state)
					}
				})
				assert.Equal(t, []string{"license_required"}, enabled)
			}
			if step.licensed == system {
				assert.Equal(t, "License required", functionRowByURI(t, rows, system)["Data availability"])
			}
			values := sourceTestMetricByResource(t, c.MetricStore().Read(metrix.ReadFlatten()), "volume_remaining_capacity", "")
			if step.volumeAvailability == "Available" {
				assert.Equal(t, map[string]float64{"Volume": 37}, values)
			} else {
				assert.Empty(t, values)
			}
			assert.NotContains(t, logs.String(), "private diagnostic detail")
			if step.name == "first poll with license refusal" {
				assert.Contains(t, logs.String(), "Redfish collection members requiring a license: 1")
				assert.NotContains(t, logs.String(), gated)
			}
		})
	}
	t.Run("service root", func(t *testing.T) {
		active.Store(refusals{licensed: root})
		collectFunctionCycle(t, c)
		status, ok := c.MetricStore().Read().StateSet("collection_status", labels)
		require.True(t, ok)
		assert.True(t, status.States["unavailable"])
		assert.Equal(t, http.StatusServiceUnavailable, c.funcRouter.Handle(t.Context(), "hardware", nil).Status)
	})
}
