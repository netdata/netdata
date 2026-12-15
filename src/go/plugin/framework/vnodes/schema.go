// SPDX-License-Identifier: GPL-3.0-or-later

package vnodes

import (
	"encoding/json"
	"strings"
)

// ConfigSchemaFor omits acquisition controls from plugins without an adapter.
func ConfigSchemaFor(snmpSupported bool) string {
	if snmpSupported {
		return ConfigSchema
	}
	return staticConfigSchema
}

var staticConfigSchema = func() string {
	var doc map[string]map[string]any
	if err := json.Unmarshal([]byte(ConfigSchema), &doc); err != nil {
		panic(err)
	}
	schema, ui := doc["jsonSchema"], doc["uiSchema"]
	delete(schema["properties"].(map[string]any), "mode")
	delete(schema, "dependencies")
	if rules := rulesWithoutMode(schema["allOf"].([]any)); len(rules) > 0 {
		schema["allOf"] = rules
	} else {
		delete(schema, "allOf")
	}
	schema["required"] = []string{"guid"}
	delete(ui, "mode")
	delete(ui, "mode_snmp")
	ui["ui:order"] = []string{"hostname", "guid", "labels", "stale_after", "ha"}
	properties := schema["properties"].(map[string]any)
	properties["hostname"].(map[string]any)["description"] = "Display hostname. Omit to use the resource name."
	properties["guid"].(map[string]any)["description"] = "Unique node UUID. Changing this value creates a new node; existing history stays with the old UUID."
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(raw)
}()

// rulesWithoutMode keeps the cross-field rules that do not depend on mode,
// which the static form does not offer.
func rulesWithoutMode(rules []any) []any {
	var kept []any
	for _, rule := range rules {
		cond, _ := rule.(map[string]any)["if"].(map[string]any)
		raw, err := json.Marshal(cond)
		if err != nil {
			panic(err)
		}
		if !strings.Contains(string(raw), `"mode"`) {
			kept = append(kept, rule)
		}
	}
	return kept
}
