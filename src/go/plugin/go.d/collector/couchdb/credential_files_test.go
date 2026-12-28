// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMissingBearerFileStopsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached CouchDB without its configured bearer file")
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.Databases = "db1"
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	// Exercise the request-time read without relying on an installed credential reader.
	c.BearerTokenFile = filepath.Join(t.TempDir(), "missing-token")
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "bearer token file")
}

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}
