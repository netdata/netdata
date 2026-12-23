// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"errors"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
)

// The job is fixed. An operator can grant permission only in the local policy.
type RuntimeConfig struct{ StateDir, ProcDir string }

func (r RuntimeConfig) validate() error {
	if !filepath.IsAbs(r.StateDir) || !filepath.IsAbs(r.ProcDir) {
		return errors.New("absolute state and procfs paths are required")
	}
	return nil
}

var ErrDisabled = errors.New("Java application monitoring is disabled by local policy")

func (c *Collector) policy() (consent.Policy, error) {
	p, err := c.readPolicy()
	if err != nil {
		return consent.Policy{}, err
	}
	if !p.Enabled {
		return consent.Policy{}, ErrDisabled
	}
	return p, nil
}
