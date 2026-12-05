// SPDX-License-Identifier: GPL-3.0-or-later

package discovery

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/require"
)

func snmpConfig(t *testing.T, name, address string) *vnodes.Config {
	t.Helper()
	var c vnodes.Config
	require.NoError(t, json.Unmarshal([]byte(`{"name":"`+name+`","mode":"snmp","mode_snmp":{"address":"`+address+`","credentials":{"community":"fixture"}},"labels":{"site":"override"}}`), &c))
	c.SourceType = "dyncfg"
	c.Source = "user=test"
	require.NoError(t, c.Validate())
	return &c
}
func commitConfig(t *testing.T, vc *VNodeConfiguration, c *vnodes.Config) {
	t.Helper()
	current, _ := vc.Lookup(c.Name)
	p, err := vc.PrepareUpsert(c.Name, current.Revision, c)
	require.NoError(t, err)
	_, err = p.Commit()
	require.NoError(t, err)
}

func TestLookupGUIDBeforeMetadataAcquisition(t *testing.T) {
	vc, err := NewVNodeConfigurationWithInitial(nil)
	require.NoError(t, err)
	c := snmpConfig(t, "router", "test-device")
	commitConfig(t, vc, c)
	snapshot, ok := vc.Lookup("router")
	require.True(t, ok)
	require.Nil(t, snapshot.Vnode)
	guid, ok := vc.LookupGUID("router")
	require.True(t, ok)
	want, err := vnodes.ConfiguredGUIDKey(c.IdentityGUID())
	require.NoError(t, err)
	require.Equal(t, want, guid)
	_, ok = vc.LookupGUID("unknown")
	require.False(t, ok)
}
func publishMetadata(t *testing.T, vc *VNodeConfiguration, token *AcquisitionToken, m *vnodes.Metadata, failed bool) {
	t.Helper()
	p, err := vc.PrepareMetadata(token, m, failed)
	require.NoError(t, err)
	_, err = p.Commit()
	require.NoError(t, err)
}
func TestSNMPAcquisitionUsesCurrentOverridesAndRetainsLastGood(t *testing.T) {
	vc := newTestVNodeConfiguration(t)
	c := snmpConfig(t, "router", "device")
	commitConfig(t, vc, c)
	pending, ok := vc.Lookup("router")
	require.True(t, ok)
	require.Nil(t, pending.Vnode)
	token, _ := vc.Acquisition("router")
	c.Labels["site"] = "new override"
	commitConfig(t, vc, c)
	unchanged, _ := vc.Acquisition("router")
	require.Same(t, token, unchanged)
	raw := &vnodes.Metadata{Hostname: "device-name", Labels: map[string]string{"site": "acquired", "serial": "first"}}
	publishMetadata(t, vc, token, raw, true)
	first, _ := vc.Lookup("router")
	require.Equal(t, "new override", first.Vnode.Labels["site"])
	require.Equal(t, "device-name", first.Vnode.Hostname)
	raw.Labels["serial"] = "mutated"
	again, _ := vc.Lookup("router")
	require.Equal(t, "first", again.Vnode.Labels["serial"])
	publishMetadata(t, vc, token, &vnodes.Metadata{Hostname: "degraded", Labels: map[string]string{}}, true)
	retained, _ := vc.Lookup("router")
	require.Equal(t, first.Vnode, retained.Vnode)
	delete(c.Labels, "site")
	commitConfig(t, vc, c)
	withoutOverride, _ := vc.Lookup("router")
	require.Equal(t, "acquired", withoutOverride.Vnode.Labels["site"])
	c.ModeSNMP.Credentials.Community = "rotated"
	commitConfig(t, vc, c)
	rotated, _ := vc.Acquisition("router")
	require.NotSame(t, token, rotated)
	_, err := vc.PrepareMetadata(token, raw, false)
	require.ErrorIs(t, err, ErrVNodeRevision)
	publishMetadata(t, vc, rotated, nil, true)
	kept, _ := vc.Lookup("router")
	require.Equal(t, "first", kept.Vnode.Labels["serial"])
	publishMetadata(t, vc, rotated, &vnodes.Metadata{Hostname: "new-name", Labels: map[string]string{"serial": "second"}}, false)
	updated, _ := vc.Lookup("router")
	require.Equal(t, "new-name", updated.Vnode.Hostname)
	require.NotContains(t, updated.Vnode.Labels, "site")
	for _, snapshot := range []jobruntime.VnodeSnapshot{first, retained, withoutOverride, kept, updated} {
		require.Equal(t, pending.Incarnation, snapshot.Incarnation, "metadata, health, labels and credential edits preserve lifetime")
	}
	authored, _ := vc.Authored("router")
	require.Empty(t, authored.Config.Hostname)
	require.False(t, authored.Failed)
}
func TestSNMPRemoveReaddFencesPreparedAndAcquiredResults(t *testing.T) {
	vc := newTestVNodeConfiguration(t)
	c := snmpConfig(t, "router", "device")
	commitConfig(t, vc, c)
	token, _ := vc.Acquisition("router")
	late, err := vc.PrepareMetadata(token, &vnodes.Metadata{Hostname: "old"}, false)
	require.NoError(t, err)
	old, _ := vc.Lookup("router")
	removal, err := vc.PrepareRemove("router", old.Revision)
	require.NoError(t, err)
	_, err = removal.Commit()
	require.NoError(t, err)
	commitConfig(t, vc, c)
	_, err = late.Commit()
	require.ErrorIs(t, err, ErrVNodeRevision)
	_, err = vc.PrepareMetadata(token, &vnodes.Metadata{Hostname: "old"}, false)
	require.ErrorIs(t, err, ErrVNodeRevision)
	current, _ := vc.Lookup("router")
	require.Nil(t, current.Vnode)
	require.NotEqual(t, old.Incarnation, current.Incarnation)
}
func TestSNMPReservesIdentityBeforeReadinessAndRejectsHostnameCollision(t *testing.T) {
	vc := newTestVNodeConfiguration(t)
	a := snmpConfig(t, "a", "device-a")
	b := snmpConfig(t, "b", "device-b")
	commitConfig(t, vc, a)
	same := snmpConfig(t, "same", "device-a")
	_, err := vc.PrepareUpsert("same", 0, same)
	require.ErrorContains(t, err, "duplicate")
	commitConfig(t, vc, b)
	ta, _ := vc.Acquisition("a")
	tb, _ := vc.Acquisition("b")
	publishMetadata(t, vc, ta, &vnodes.Metadata{Hostname: "shared-name"}, false)
	publishMetadata(t, vc, tb, &vnodes.Metadata{Hostname: "shared-name"}, false)
	pending, _ := vc.Authored("b")
	require.Nil(t, pending.Snapshot.Vnode)
	require.True(t, pending.Failed)
	publishMetadata(t, vc, tb, &vnodes.Metadata{Hostname: "unique-name"}, false)
	ready, _ := vc.Authored("b")
	require.NotNil(t, ready.Snapshot.Vnode)
	require.False(t, ready.Failed)
}

// An acquisition commits a new vnode revision with the authored configuration
// unchanged: the identity GUID and ha the node rule reads stay as they were,
// and the snapshot's GUID is the identity GUID, derived for SNMP.
func TestAcquisitionKeepsVnodeOwnership(t *testing.T) {
	vc := newTestVNodeConfiguration(t)
	c := snmpConfig(t, "router", "device")
	c.HA = &ownershipunit.Option{Name: "router"}
	staleAfter := confopt.Duration(time.Minute)
	c.StaleAfter = &staleAfter
	require.NoError(t, c.Validate())
	commitConfig(t, vc, c)
	token, _ := vc.Acquisition("router")

	prepared, err := vc.PrepareMetadata(token, &vnodes.Metadata{Hostname: "device-name"}, false)
	require.NoError(t, err)
	id, before, after := prepared.Change()
	require.Equal(t, "router", id)
	require.NotNil(t, before)
	require.NotNil(t, after)
	require.Equal(t, before.IdentityGUID(), after.IdentityGUID())
	require.Equal(t, before.HA, after.HA)

	snapshot, err := prepared.Commit()
	require.NoError(t, err)
	require.NotNil(t, snapshot.Vnode)
	require.Equal(t, c.IdentityGUID(), snapshot.Vnode.GUID)
}
