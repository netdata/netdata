// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseExplainJSON_Invalid(t *testing.T) {
	tests := map[string]string{
		"empty":            ``,
		"not an array":     `{"Plan": {"Node Type": "Result"}}`,
		"extra document":   `[{"Plan":{}}] []`,
		"non-object child": `[{"Plan":{"Plans":[false]}}]`,
		"empty array":      `[]`,
		"no plan":          `[{"Settings": {}}]`,
		"truncated":        `[{"Plan": {"Node Type": "Result", "Plans": [`,
		"plans not array":  `[{"Plan": {"Node Type": "Result", "Plans": {}}}]`,
	}

	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParseJSON([]byte(input))
			assert.Error(t, err)
		})
	}
}
