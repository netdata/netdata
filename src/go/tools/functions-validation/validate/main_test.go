// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	topologyv1 "github.com/netdata/netdata/go/plugins/pkg/topology/v1"
)

func TestTopologyV1FixturesValidate(t *testing.T) {
	schemaBytes := readTestFile(t, filepath.Join("..", "..", "..", "..", "plugins.d", "FUNCTION_TOPOLOGY_SCHEMA.json"))
	fixtures, err := filepath.Glob(filepath.Join("..", "fixtures", "topology-v1", "*.json"))
	if err != nil {
		t.Fatalf("glob fixtures: %v", err)
	}
	if len(fixtures) != 5 {
		t.Fatalf("expected 5 topology fixtures, got %d", len(fixtures))
	}

	for _, fixture := range fixtures {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			inputBytes := readTestFile(t, fixture)
			if _, err := validateJSON(schemaBytes, inputBytes); err != nil {
				t.Fatalf("validate fixture: %v", err)
			}
		})
	}
}

func TestTopologyV1EnvelopeVersionValidates(t *testing.T) {
	schemaBytes := readTestFile(t, filepath.Join("..", "..", "..", "..", "plugins.d", "FUNCTION_TOPOLOGY_SCHEMA.json"))
	fixture := readTestFile(t, filepath.Join("..", "fixtures", "topology-v1", "snmp-l2.json"))

	var payload map[string]any
	if err := json.Unmarshal(fixture, &payload); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	payload["v"] = float64(3)

	inputBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	if _, err := validateJSON(schemaBytes, inputBytes); err != nil {
		t.Fatalf("validate fixture with envelope version: %v", err)
	}
}

func TestTopologyV1NotificationValidates(t *testing.T) {
	schemaBytes := readTestFile(t, filepath.Join("..", "..", "..", "..", "plugins.d", "FUNCTION_TOPOLOGY_SCHEMA.json"))
	fixture := readTestFile(t, filepath.Join("..", "fixtures", "topology-v1", "snmp-l2.json"))

	var payload map[string]any
	if err := json.Unmarshal(fixture, &payload); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	payload["data"].(map[string]any)["notifications"] = []any{
		map[string]any{
			"severity":         "error",
			"code":             "source.unavailable",
			"message":          "A requested source did not return topology data.",
			"affected_node_id": "node-a",
		},
	}

	inputBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	validated, err := validateJSON(schemaBytes, inputBytes)
	if err != nil {
		t.Fatalf("validate fixture with notification: %v", err)
	}
	if validated.(map[string]any)["status"] != float64(200) {
		t.Fatalf("expected non-terminal notification response status 200")
	}
}

func TestFunctionUISchemaValidationSkipsTopologySemanticsForTableResponses(t *testing.T) {
	schemaBytes := readTestFile(t, filepath.Join("..", "..", "..", "..", "plugins.d", "FUNCTION_UI_SCHEMA.json"))
	input := []byte(`{
		"status": 200,
		"type": "table",
		"columns": {
			"name": {"index": 0, "name": "Name", "type": "string", "visualization": "value"}
		},
		"data": [["row-a"]]
	}`)

	if _, err := validateJSON(schemaBytes, input); err != nil {
		t.Fatalf("validate table response: %v", err)
	}
}

func TestValidationSkipsTopologySemanticsForNonTopologyObjectData(t *testing.T) {
	schemaBytes := []byte(`{"type": "object"}`)
	input := []byte(`{
		"status": 200,
		"type": "custom",
		"data": {
			"schema_version": "netdata.topology.v1"
		}
	}`)

	if _, err := validateJSON(schemaBytes, input); err != nil {
		t.Fatalf("validate custom response: %v", err)
	}
}

func TestCountRowsUsesActorsWhenTopologyHasNoLinks(t *testing.T) {
	payload := decodeTestJSON(t, `{
		"status": 200,
		"type": "topology",
		"data": {
			"schema_version": "netdata.topology.v1",
			"dictionaries": {"strings": ["node"]},
			"actors": {
				"rows": 2,
				"columns": [{"id": "type", "type": "string_ref", "dictionary": "strings"}],
				"values": [{"codec": "const", "value": 0}]
			},
			"links": {"rows": 0, "columns": [], "values": []}
		}
	}`)

	rows, err := countRows(payload)
	if err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 2 {
		t.Fatalf("expected actor rows when there are no links, got %d", rows)
	}
}

func TestCountRowsDoesNotTreatNonTopologyObjectDataAsGraph(t *testing.T) {
	payload := decodeTestJSON(t, `{
		"status": 200,
		"type": "custom",
		"data": {
			"schema_version": "netdata.topology.v1",
			"actors": {"rows": 4, "columns": [], "values": []},
			"links": {"rows": 1, "columns": [], "values": []}
		}
	}`)

	_, err := countRows(payload)
	if err == nil {
		t.Fatal("expected non-array data error")
	}
	if !strings.Contains(err.Error(), "data is not an array") {
		t.Fatalf("expected non-array data error, got %v", err)
	}
}

func TestTopologySemanticChecksRejectColumnLengthMismatch(t *testing.T) {
	payload := decodeTestJSON(t, `{
		"status": 200,
		"type": "topology",
		"data": {
			"schema_version": "netdata.topology.v1",
			"dictionaries": {"strings": ["node"]},
			"actors": {
				"rows": 2,
				"columns": [{"id": "type", "type": "string_ref", "dictionary": "strings"}],
				"values": [{"codec": "values", "values": [0]}]
			},
			"links": {"rows": 0, "columns": [], "values": []}
		}
	}`)

	err := topologyv1.ValidateDecodedResponse(payload)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "decoded length mismatch") {
		t.Fatalf("expected decoded length mismatch, got %v", err)
	}
}

func TestTopologySemanticChecksRejectOutOfBoundsActorReference(t *testing.T) {
	payload := decodeTestJSON(t, `{
		"status": 200,
		"type": "topology",
		"data": {
			"schema_version": "netdata.topology.v1",
			"dictionaries": {"strings": ["node", "depends_on"]},
			"actors": {
				"rows": 1,
				"columns": [{"id": "type", "type": "string_ref", "dictionary": "strings"}],
				"values": [{"codec": "const", "value": 0}]
			},
			"links": {
				"rows": 1,
				"columns": [
					{"id": "src_actor", "type": "actor_ref"},
					{"id": "dst_actor", "type": "actor_ref"},
					{"id": "type", "type": "string_ref", "dictionary": "strings"}
				],
				"values": [
					{"codec": "const", "value": 0},
					{"codec": "const", "value": 2},
					{"codec": "const", "value": 1}
				]
			}
		}
	}`)

	err := topologyv1.ValidateDecodedResponse(payload)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "actor reference out of bounds") {
		t.Fatalf("expected actor reference bounds error, got %v", err)
	}
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func decodeTestJSON(t *testing.T, input string) any {
	t.Helper()
	var payload any
	if err := json.Unmarshal([]byte(input), &payload); err != nil {
		t.Fatalf("decode test JSON: %v", err)
	}
	return payload
}

func TestCheckSuccess(t *testing.T) {
	tests := map[string]struct {
		response string
		wantErr  bool
	}{
		"rows": {
			response: `{"status":200,"type":"table","columns":{},"data":[[1]]}`,
		},
		"no rows": {
			response: `{"status":200,"type":"table","columns":{},"data":[]}`,
		},
		"error status": {
			response: `{"status":500,"errorMessage":"query failed"}`,
			wantErr:  true,
		},
		"error message with status 200": {
			response: `{"status":200,"errorMessage":"query failed"}`,
			wantErr:  true,
		},
		"no status": {
			response: `{"data":[]}`,
			wantErr:  true,
		},
		"no object": {
			response: `[]`,
			wantErr:  true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var payload any
			require.NoError(t, json.Unmarshal([]byte(test.response), &payload))

			err := checkSuccess(payload)

			if test.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}
