// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// configInput checks the original spelling of a job before the shared map
// decoder resolves aliases, coerces scalars or drops duplicate settings.
type configInput struct{}

func (configInput) ValidateFile(data []byte) error {
	root, err := parseConfigObject(data)
	if err != nil {
		return err
	}
	if len(root.Content) != 2 || !isScalar(root.Content[0], "!!str", "jobs") ||
		!isSequence(root.Content[1]) || len(root.Content[1].Content) != 1 {
		return errors.New("expected exactly one Java job under jobs")
	}
	return validateJob(root.Content[1].Content[0])
}

func (configInput) ValidateJob(data []byte, contentType string) error {
	if contentType == "application/json" && !json.Valid(data) {
		return errors.New("invalid Java job JSON")
	}
	job, err := parseConfigObject(data)
	if err != nil {
		return err
	}
	return validateJob(job)
}

func parseConfigObject(data []byte) (*yaml.Node, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if d.Decode(&doc) != nil || len(doc.Content) != 1 ||
		d.Decode(new(yaml.Node)) != io.EOF || !isMapping(doc.Content[0]) {
		return nil, errors.New("expected one Java configuration object")
	}
	return doc.Content[0], nil
}

func validateJob(job *yaml.Node) error {
	if !isMapping(job) {
		return errors.New("expected a Java job object")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(job.Content); i += 2 {
		key, value := job.Content[i], job.Content[i+1]
		if !isScalar(key, "!!str", key.Value) || seen[key.Value] {
			return errors.New("invalid or duplicate Java job setting")
		}
		seen[key.Value] = true
		if err := validateSetting(key.Value, value); err != nil {
			return err
		}
	}
	return nil
}

func validateSetting(name string, value *yaml.Node) error {
	switch name {
	case "name":
		if !isScalar(value, "!!str", "java") {
			return errors.New("the Java job must be named java")
		}
	case "update_every":
		if !isScalar(value, "!!int", "1") {
			return errors.New("Java requires a one-second collection interval")
		}
	case "live_instrumentation":
		if !isScalar(value, "!!bool", "true") && !isScalar(value, "!!bool", "false") {
			return errors.New("live_instrumentation must be true or false")
		}
	case "include":
		// An unquoted leading ! makes the first pattern a YAML tag.
		if !isScalar(value, "!!str", value.Value) {
			return errors.New("include must be a string in quotes")
		}
		_, err := parseInclude(value.Value)
		return err
	default:
		return fmt.Errorf("unsupported Java job setting %q", name)
	}
	return nil
}

// isPlain refuses anchors and explicit tags, which change a value's meaning.
func isPlain(n *yaml.Node) bool { return n.Anchor == "" && n.Style&yaml.TaggedStyle == 0 }

func isMapping(n *yaml.Node) bool {
	return isPlain(n) && n.Kind == yaml.MappingNode && n.Tag == "!!map"
}

func isSequence(n *yaml.Node) bool {
	return isPlain(n) && n.Kind == yaml.SequenceNode && n.Tag == "!!seq"
}

func isScalar(n *yaml.Node, tag, value string) bool {
	return isPlain(n) && n.Kind == yaml.ScalarNode && n.Tag == tag && n.Value == value
}
