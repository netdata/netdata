// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"errors"
	"testing"

	driver "gopkg.in/rethinkdb/rethinkdb-go.v6"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"

	"github.com/stretchr/testify/assert"
)

func TestDescribeError(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantPublic string
	}{
		"query timeout": {
			err:        driver.ErrQueryTimeout,
			wantPublic: "query timed out",
		},
		"rejected login": {
			err:        driver.RQLAuthError{},
			wantPublic: "login failed",
		},
		"missing permission": {
			err:        driver.RQLRuntimeError{},
			wantPublic: "permission denied",
		},
		"another error of a query": {
			err: driver.RQLInternalError{},
		},
		"another error": {
			err: errors.New("connection refused"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := describeError(tc.err)

			public, ok := dyncfg.PublicMessage(err)
			assert.Equal(t, tc.wantPublic, public)
			assert.Equal(t, tc.wantPublic != "", ok)
			assert.ErrorIs(t, err, tc.err)
		})
	}
}
