// SPDX-License-Identifier: GPL-3.0-or-later

// Package jobconfig decodes configuration for local kernel collectors.
package jobconfig

import "fmt"

// DecodeLocal rejects a remote binding even when the job is disabled. Start
// with the collector defaults and commit them only after a successful decode.
func DecodeLocal[T any](decode func(any) error, module string, config *T) error {
	job := struct {
		Config T      `yaml:",inline"`
		Vnode  string `yaml:"vnode"`
	}{Config: *config}
	if err := decode(&job); err != nil {
		return err
	}
	if job.Vnode != "" {
		return fmt.Errorf("%s collects only from the local host. Remove vnode from the job configuration", module)
	}
	*config = job.Config
	return nil
}
