// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetGKEClusterName(t *testing.T) {
	const (
		projectPath  = "/computeMetadata/v1/project/project-id"
		locationPath = "/computeMetadata/v1/instance/attributes/cluster-location"
		namePath     = "/computeMetadata/v1/instance/attributes/cluster-name"
	)
	tests := map[string]struct {
		metadata map[string]string
		want     string
		wantErr  bool
	}{
		"all values": {
			metadata: map[string]string{projectPath: "project", locationPath: "location", namePath: "name"},
			want:     "gke_project_location_name",
		},
		"no project": {
			metadata: map[string]string{locationPath: "location", namePath: "name"},
			wantErr:  true,
		},
		"no location": {
			metadata: map[string]string{projectPath: "project", namePath: "name"},
			wantErr:  true,
		},
		"no name": {
			metadata: map[string]string{projectPath: "project", locationPath: "location"},
			wantErr:  true,
		},
		"empty name": {
			metadata: map[string]string{projectPath: "project", locationPath: "location", namePath: ""},
			wantErr:  true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{
				Transport: roundTripFunc(func(req *http.Request) *http.Response {
					resp := httptest.NewRecorder()
					value, ok := test.metadata[req.URL.Path]
					if !ok || req.URL.Host != "metadata" || req.Header.Get("Metadata-Flavor") != "Google" {
						resp.WriteHeader(http.StatusNotFound)
					}
					_, _ = resp.WriteString(value)
					return resp.Result()
				}),
			}

			got, err := getGKEClusterName(t.Context(), client)

			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantErr, err != nil, "error: %v", err)
		})
	}
}

type roundTripFunc func(*http.Request) *http.Response

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req), nil }
