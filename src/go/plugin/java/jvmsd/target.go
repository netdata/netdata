// SPDX-License-Identifier: GPL-3.0-or-later

package jvmsd

import (
	"hash/maphash"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// target is what the rules of a pipeline know about one application. A changed
// target replaces the job, so nothing about single JVMs belongs here.
type target struct {
	model.Base

	// Name is the only name that the job of this application can have.
	Name        string
	Application string
	Service     string
	Account     string
	// Load is what the settings of the pipeline say about the application.
	Load string

	hash uint64
}

// Accounts choose the names of their applications. With a secret seed, none can
// choose one with the hash of another application, which would then get no job.
var hashSeed = maphash.MakeSeed()

func newTarget(app jvm.Application) target {
	return target{
		Name:        app.JobName(),
		Application: app.Name,
		Service:     app.Service,
		Account:     app.Account,
		hash:        maphash.Comparable(hashSeed, app),
	}
}

func (t *target) TUID() string { return t.Name }
func (t *target) Hash() uint64 { return t.hash }

// targetGroup holds all targets of one pipeline.
type targetGroup struct {
	source  string
	targets []model.Target
}

func (g *targetGroup) Provider() string        { return provider }
func (g *targetGroup) Source() string          { return g.source }
func (g *targetGroup) Targets() []model.Target { return g.targets }
