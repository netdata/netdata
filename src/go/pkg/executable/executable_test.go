// SPDX-License-Identifier: GPL-3.0-or-later

package executable

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The plugin name is part of ownership unit identifiers, which must be equal
// on Linux and Windows pollers.
func TestPluginName(t *testing.T) {
	tests := map[string]struct {
		file string
		want string
	}{
		"linux go.d":          {file: "go.d.plugin", want: "go.d"},
		"windows go.d":        {file: "go.d.plugin.exe", want: "go.d"},
		"linux ibm.d":         {file: "ibm.d.plugin", want: "ibm.d"},
		"windows ibm.d":       {file: "ibm.d.plugin.exe", want: "ibm.d"},
		"development binary":  {file: "godplugin", want: "go.d"},
		"windows development": {file: "godplugin.exe", want: "go.d"},
		"test binary":         {file: "executable.test", want: "test"},
		"windows test binary": {file: "executable.test.exe", want: "test"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, pluginName(test.file))
		})
	}
}
