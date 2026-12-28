// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"iter"
	"maps"
	"regexp"
	"strings"
	"time"
)

// agentJobNamesTime limits the only read that a result can do without.
const agentJobNamesTime = 2 * time.Second

// agentJobStep matches the application name of a job step that SQL Server Agent runs, such as
// SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1).
var agentJobStep = regexp.MustCompile(`^SQLAgent - TSQL JobStep \(Job (0x[0-9A-F]{32}) : Step (\d+)\)$`)

// Without the right to read the jobs this returns no rows. A refused read would be an error of the server, and Error Info
// would show it. A name needs no consistent read, and somebody who changes a job must not stop this one.
const queryAgentJobNames = `
IF HAS_PERMS_BY_NAME(N'msdb.dbo.sysjobs', N'OBJECT', N'SELECT', N'job_id', N'COLUMN') = 1
  AND HAS_PERMS_BY_NAME(N'msdb.dbo.sysjobs', N'OBJECT', N'SELECT', N'name', N'COLUMN') = 1
SELECT CONVERT(varchar(34), CONVERT(binary(16), job_id), 1), name
FROM msdb.dbo.sysjobs WITH (NOLOCK);
`

// agentJobNames has the names of the jobs that apply looked up, by the ID in the application name. The name is empty when
// the read failed. A nil value keeps nothing for the next call.
type agentJobNames map[string]string

// apply puts the name of the job into the application names of job steps. It asks SQL Server when it does not know a job.
//
// Make it the last read of a connection: the driver closes a connection whose read reached its time limit.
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
		// Without the names the applications keep the IDs, so an error is not one of the result.
		ctx, cancel := halfOfTimeLeft(ctx, agentJobNamesTime)
		defer cancel()
		err := forEachRow(ctx, db, func(rows *sql.Rows) error {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			if _, ok := n[id]; ok {
				n[id] = strings.TrimSpace(name)
			}
			return nil
		}, queryAgentJobNames)
		if err == nil {
			// Ask for the others again: the login can get the right later. After an error do not, because
			// each read of a server that does not answer takes the whole time limit.
			maps.DeleteFunc(n, func(_, name string) bool { return name == "" })
		}
	}
	for _, s := range steps {
		if name := n[s.job]; name != "" {
			*s.application = `SQLAgent - Job "` + name + `", step ` + s.step
		}
	}
}
