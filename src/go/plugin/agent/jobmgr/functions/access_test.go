// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMethodPublicationRecordAccess(t *testing.T) {
	tests := map[string]struct {
		method funcapi.FunctionConfig
		want   string
	}{
		"public": {
			method: funcapi.FunctionConfig{ID: "public"},
			want:   "0x0000",
		},
		"same Space member": {
			method: funcapi.FunctionConfig{ID: "member", RequireSameSpace: true},
			want:   "0x0003",
		},
		"sensitive data": {
			method: funcapi.FunctionConfig{ID: "member", RequireCloud: true},
			want:   "0x0013",
		},
		"paid Space member": {
			method: funcapi.FunctionConfig{ID: "paid", RequireCloud: true, RequireCommercial: true},
			want:   "0x0017",
		},
		"paid implies signed-in": {
			method: funcapi.FunctionConfig{ID: "paid-only", RequireCommercial: true},
			want:   "0x0017",
		},
		"sensitive access with membership": {
			method: funcapi.FunctionConfig{ID: "sensitive", RequireSameSpace: true, RequireCloud: true},
			want:   "0x0013",
		},
		"paid access with membership": {
			method: funcapi.FunctionConfig{ID: "paid", RequireSameSpace: true, RequireCommercial: true},
			want:   "0x0017",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			record := methodPublicationRecord("module:"+tc.method.ID, "module", tc.method, 1)
			assert.Equal(t, tc.want, record.Access)
		})
	}
}

func TestNetworkProtocolsPublication(t *testing.T) {
	method := funcapi.FunctionConfig{
		ID:               "protocols",
		FunctionName:     "network-protocols",
		RequireSameSpace: true,
		Help:             "Linux eBPF TCP and UDP statistics (IPv4 and IPv6 combined)",
		TimeoutSeconds:   10,
		Version:          1,
	}
	record := methodPublicationRecord(funcapi.FunctionName("socket", method), "socket", method, 1)
	line, err := encodeFunctionRegistration(record)
	require.NoError(t, err)
	// The Agent parses the shipped 0x00000003 and the framework's 0x0003 as the same mask.
	require.Equal(t, "FUNCTION GLOBAL \"network-protocols\" 10 \"Linux eBPF TCP and UDP statistics (IPv4 and IPv6 combined)\" \"top\" 0x0003 100 1\n\n", string(line))
}
