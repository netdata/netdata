// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
)

func TestMethodPublicationRecordAccess(t *testing.T) {
	tests := map[string]struct {
		method funcapi.FunctionConfig
		want   string
	}{
		"public": {
			want: "0x0000",
		},
		"signed-in Space member": {
			method: funcapi.FunctionConfig{RequireSameSpace: true},
			want:   "0x0003",
		},
		"sensitive data": {
			method: funcapi.FunctionConfig{RequireCloud: true},
			want:   "0x0013",
		},
		"sensitive data and same Space": {
			method: funcapi.FunctionConfig{RequireCloud: true, RequireSameSpace: true},
			want:   "0x0013",
		},
		"paid and sensitive data": {
			method: funcapi.FunctionConfig{RequireCloud: true, RequireCommercial: true},
			want:   "0x0017",
		},
		"paid Space member": {
			method: funcapi.FunctionConfig{RequireCommercial: true},
			want:   "0x0017",
		},
		"paid and same Space": {
			method: funcapi.FunctionConfig{RequireCommercial: true, RequireSameSpace: true},
			want:   "0x0017",
		},
		"all requirements": {
			method: funcapi.FunctionConfig{RequireCommercial: true, RequireCloud: true, RequireSameSpace: true},
			want:   "0x0017",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			record := methodPublicationRecord("module:method", "module", tc.method, 1)
			assert.Equal(t, tc.want, record.Access)
		})
	}
}
