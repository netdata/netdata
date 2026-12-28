// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"errors"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
)

func TestAgentJobNames(t *testing.T) {
	const (
		invoices = "SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1)"
		reports  = "SQLAgent - TSQL JobStep (Job 0x2E79EBCC051FC344879DE5F0B2DC1EB2 : Step 12)"
		deleted  = "SQLAgent - TSQL JobStep (Job 0xD41E8F58D2BDD14EB57F84396183D441 : Step 1)"
	)
	jobs := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "name"}).
			AddRow("0xE135438585932E4D874044E0DC12268B", "Archive old invoices").
			AddRow("0x2E79EBCC051FC344879DE5F0B2DC1EB2", "Rebuild \"sales\" report ")
	}
	const query = "FROM msdb.dbo.sysjobs"

	for name, test := range map[string]struct {
		prepare func(sqlmock.Sqlmock)
		reads   [][]string
		want    [][]string
	}{
		"no job": {
			reads: [][]string{{"shop", "", "SQLAgent - Job Manager"}},
			want:  [][]string{{"shop", "", "SQLAgent - Job Manager"}},
		},
		"one query for all jobs, and another one for a new job": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnRows(jobs())
				mock.ExpectQuery(query).WillReturnRows(jobs())
			},
			reads: [][]string{{invoices, "shop", deleted, invoices}, {deleted, invoices}, {reports}},
			want: [][]string{
				{`SQLAgent - Job "Archive old invoices", step 1`, "shop", deleted, `SQLAgent - Job "Archive old invoices", step 1`},
				{deleted, `SQLAgent - Job "Archive old invoices", step 1`},
				{`SQLAgent - Job "Rebuild "sales" report", step 12`},
			},
		},
		"the login cannot read the jobs": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(query).WillReturnError(errors.New("the SELECT permission was denied"))
			},
			reads: [][]string{{invoices}, {invoices}},
			want:  [][]string{{invoices}, {invoices}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			if test.prepare != nil {
				test.prepare(mock)
			}
			names := make(agentJobNames)
			var got [][]string
			for _, applications := range test.reads {
				applications = slices.Clone(applications)
				names.apply(t.Context(), db, func(yield func(*string) bool) {
					for i := range applications {
						if !yield(&applications[i]) {
							return
						}
					}
				})
				got = append(got, applications)
			}
			assert.Equal(t, test.want, got)
		})
	}
}
