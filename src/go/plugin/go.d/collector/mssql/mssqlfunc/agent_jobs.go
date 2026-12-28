// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"iter"
	"regexp"
	"strings"
	"time"
)

// agentJobNamesTime limits the only read that a result can do without.
const agentJobNamesTime = 2 * time.Second

// agentJobStep matches the application name of a job step that SQL Server Agent runs, such as
// SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1).
var agentJobStep = regexp.MustCompile(`^SQLAgent - TSQL JobStep \(Job (0x[0-9A-F]{32}) : Step (\d+)\)$`)

// A name needs no consistent read, and somebody who changes a job must not stop this one.
const queryAgentJobNames = `
SELECT CONVERT(varchar(34), CONVERT(binary(16), job_id), 1), name
FROM msdb.dbo.sysjobs WITH (NOLOCK);
`

// agentJobNames has the jobs that apply looked up, by the ID in the application name. The name is empty for a job that
// was deleted, or when the login cannot read the jobs. A nil value keeps nothing for the next call.
type agentJobNames map[string]string

// apply puts the name of the job into the application names of job steps. It asks SQL Server once for each new job.
func (n agentJobNames) apply(ctx context.Context, db Queryer, applications iter.Seq[*string]) {
	if n == nil {
		n = make(agentJobNames)
	}
	type jobStep struct {
		application *string
		job, step   string
	}
	var steps []jobStep
	unknown := false
	for application := range applications {
		match := agentJobStep.FindStringSubmatch(*application)
		if match == nil {
			continue
		}
		steps = append(steps, jobStep{
			application: application,
			job:         match[1],
			step:        match[2],
		})
		if _, ok := n[match[1]]; !ok {
			n[match[1]] = ""
			unknown = true
		}
	}
	if unknown {
		// Without the names the applications keep the IDs, so an error changes nothing else.
		ctx, cancel := halfOfTimeLeft(ctx, agentJobNamesTime)
		defer cancel()
		_ = forEachRow(ctx, db, func(rows *sql.Rows) error {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			if _, ok := n[id]; ok {
				n[id] = strings.TrimSpace(name)
			}
			return nil
		}, queryAgentJobNames)
	}
	for _, s := range steps {
		if name := n[s.job]; name != "" {
			*s.application = `SQLAgent - Job "` + name + `", step ` + s.step
		}
	}
}
