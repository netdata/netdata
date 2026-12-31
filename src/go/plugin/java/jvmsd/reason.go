// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// WhyNoJob tells why an application has no running job, and what to do about it.
// The holder is another application whose running job has the same name, if any.
func (a *Applications) WhyNoJob(app, holder jvm.Application) string {
	a.mu.Lock()
	obstacle, off, creating := a.waiting[app], len(a.pipelines) == 0, a.creating(app)
	a.mu.Unlock()
	if holder == (jvm.Application{}) {
		holder = obstacle.holder
	}
	switch {
	case holder != jvm.Application{}:
		return fmt.Sprintf(`Another application, "%s" of %s, has the same job name %s. `+
			"Rename the JAR or the service of one of them to monitor both.", holder.Name, owner(holder), app.JobName())
	case off:
		return "No running job, because the service discovery jvm is off or has wrong settings, " +
			"which the Netdata log explains. " +
			"To monitor the application, enable or correct the discovery, or " + addJob(app)
	case creating:
		return fmt.Sprintf("Netdata creates the job %s now. This takes a few seconds.", app.JobName())
	case obstacle.kind == tooYoung:
		return fmt.Sprintf("Netdata creates the job %s when the application has been running for a minute. "+
			"If it ends earlier, %s", app.JobName(), addJob(app))
	case obstacle.kind == accountLimit:
		return fmt.Sprintf("No job, because Netdata creates them for at most %d applications of one account. "+
			"To monitor the application, %s", maxPerAccount, addJob(app))
	default:
		return fmt.Sprintf("No running job. If the job %s exists, enable or restart it. Otherwise %s",
			app.JobName(), addJob(app))
	}
}

// creating reports whether the job can still be on its way. The caller holds mu.
func (a *Applications) creating(app jvm.Application) bool {
	known := a.known[app]
	now := a.now()
	return known != nil && (now.Sub(known.since) < creation || now.Sub(a.followed) < creation)
}

// addJob describes the job completely. Users copy the values, so a backslash in the
// name of a service must not be escaped.
func addJob(app jvm.Application) string {
	field, value := "service", app.Service
	if app.Service == "" {
		field, value = "account", app.Account
	}
	return fmt.Sprintf(`add the job %s with application "%s", %s "%s" and load "startup" or "runtime".`,
		app.JobName(), app.Name, field, value)
}

func owner(app jvm.Application) string {
	if app.Service != "" {
		return fmt.Sprintf(`the service "%s"`, app.Service)
	}
	return fmt.Sprintf(`the account "%s"`, app.Account)
}
