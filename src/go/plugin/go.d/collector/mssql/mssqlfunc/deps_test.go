// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNewServerInfo(t *testing.T) {
	tests := map[string]struct {
		version string
		edition int
		want    ServerInfo
	}{
		"SQL Server 2022": {
			version: "16.0.4175.1",
			edition: 3,
			want:    ServerInfo{MajorVersion: 16},
		},
		"Azure SQL Database": {
			version: "12.0.2000.8",
			edition: 5,
			want: ServerInfo{
				MajorVersion:     12,
				AzureSQLDatabase: true,
			},
		},
		"Azure SQL Managed Instance": {
			version: "12.0.2000.8",
			edition: 8,
			want: ServerInfo{
				MajorVersion:            12,
				AzureSQLManagedInstance: true,
			},
		},
		"version that is no number": {
			version: "invalid",
			edition: 3,
		},
		"version out of range": {
			version: "99999999999999999999.0",
			edition: 3,
		},
		"no version": {
			edition: 3,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, NewServerInfo(test.version, test.edition))
		})
	}
}
