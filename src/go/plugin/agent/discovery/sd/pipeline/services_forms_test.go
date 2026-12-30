// SPDX-License-Identifier: GPL-3.0-or-later

package pipeline

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// One expression that does not parse stops the whole pipeline, so the forms must not teach one.
func TestDiscoveryFormMatchHintsParse(t *testing.T) {
	functionList := regexp.MustCompile(`\*\*Functions:\*\* (.+)`)
	expression := regexp.MustCompile(`{{.+?}}`)

	files, err := filepath.Glob("../../../../go.d/discovery/sdext/config_schema_*.json")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, path := range files {
		t.Run(filepath.Base(path), func(t *testing.T) {
			bs, err := os.ReadFile(path)
			require.NoError(t, err)
			var form struct {
				UISchema struct {
					Services struct {
						Items struct {
							Match struct {
								Placeholder string `json:"ui:placeholder"`
								Help        string `json:"ui:help"`
							} `json:"match"`
						} `json:"items"`
					} `json:"services"`
				} `json:"uiSchema"`
			}
			require.NoError(t, json.Unmarshal(bs, &form))
			match := form.UISchema.Services.Items.Match

			hints := expression.FindAllString(match.Placeholder+"\n"+match.Help, -1)
			require.NotEmpty(t, hints)
			if list := functionList.FindStringSubmatch(match.Help); list != nil {
				for name := range strings.SplitSeq(list[1], ", ") {
					hints = append(hints, "{{ "+name+" }}")
				}
			}

			for _, hint := range hints {
				_, err := newServiceRules([]ServiceRuleConfig{{ID: "hint", Match: hint}})
				assert.NoError(t, err, hint)
			}
		})
	}
}
