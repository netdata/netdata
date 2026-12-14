// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	_ "embed"
	"encoding/json"
)

// jobForm is the option's section of a collector job form, the one source of
// the copies in every collector's DynCfg schema that offers the option.
//
//go:embed form_job.json
var jobForm []byte

// JobFormSection is the option's section of a collector job form. Every
// collector form that offers the option carries an exact copy: Property as
// the "ha" property, UISchema as its uiSchema entry and, when the form has a
// "vnode" property, VnodeRule in the root "allOf", which refuses the option
// next to a vnode as the plugin does.
type JobFormSection struct {
	Property  map[string]any `json:"property"`
	UISchema  map[string]any `json:"uiSchema"`
	VnodeRule map[string]any `json:"vnodeRule"`
}

// JobForm returns a fresh copy of the job form section; callers may change it.
func JobForm() JobFormSection {
	var section JobFormSection
	if err := json.Unmarshal(jobForm, &section); err != nil {
		panic("ownershipunit: form_job.json: " + err.Error())
	}
	return section
}
