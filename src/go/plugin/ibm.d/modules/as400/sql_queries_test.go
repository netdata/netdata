//go:build cgo

package as400

import (
	"strings"
	"testing"
)

func TestBuildActiveJobQuery(t *testing.T) {
	t.Run("wildcard job number", func(t *testing.T) {
		query := buildActiveJobQuery(activeJobTarget{
			Number: "*", User: "APPMGR", Name: "MYAPP",
		})

		for _, filter := range []string{
			"JOB_NAME_FILTER => 'MYAPP'",
			"CURRENT_USER_LIST_FILTER => 'APPMGR'",
		} {
			if !strings.Contains(query, filter) {
				t.Errorf("wildcard query is missing %q", filter)
			}
		}
		if strings.Contains(query, "WHERE JOB_NUMBER") {
			t.Error("wildcard query should omit the job-number filter")
		}
	})

	t.Run("exact job number", func(t *testing.T) {
		query := buildActiveJobQuery(activeJobTarget{
			Number: "123456", User: "APPMGR", Name: "MYAPP",
		})

		if !strings.Contains(query, "WHERE JOB_NUMBER = '123456'") {
			t.Error("exact query should filter by job number 123456")
		}
	})
}
