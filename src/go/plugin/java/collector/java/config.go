// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strconv"

	"gopkg.in/yaml.v3"
)

// Runtime paths are supplied by the plugin and cannot be changed by a job.
type RuntimeConfig struct{ StateDir, ProcDir string }

type Config struct {
	LiveInstrumentation bool     `yaml:"live_instrumentation" json:"live_instrumentation"`
	ExcludeUIDs         []uint32 `yaml:"exclude_uids" json:"exclude_uids"`
}

func defaultConfig() *Config { return &Config{ExcludeUIDs: []uint32{}} }

func (c *Collector) validate() (map[uint32]bool, error) {
	if !filepath.IsAbs(c.runtime.StateDir) || !filepath.IsAbs(c.runtime.ProcDir) {
		return nil, errors.New("absolute state and procfs paths are required")
	}
	return indexUIDs(c.ExcludeUIDs)
}

func (c *Collector) allows(uid uint32) bool {
	return c.LiveInstrumentation && !c.excluded[uid]
}

var errUIDs = errors.New("exclude_uids must be a list of unique decimal UIDs from 1 to 4294967294")

func indexUIDs(ids []uint32) (map[uint32]bool, error) {
	seen := make(map[uint32]bool, len(ids))
	for _, uid := range ids {
		if uid == 0 || uid == 1<<32-1 || seen[uid] {
			return nil, errUIDs
		}
		seen[uid] = true
	}
	return seen, nil
}

// Validate the original spelling before the shared map decoder resolves
// aliases, coerces scalars or drops duplicate settings.
type configInput struct{}

func (configInput) ValidateFile(data []byte) error {
	root, err := configDocument(data)
	if err != nil {
		return err
	}
	if len(root.Content) != 2 || !literal(root.Content[0], "!!str", "jobs") ||
		!sequence(root.Content[1]) || len(root.Content[1].Content) != 1 {
		return errors.New("expected exactly one Java job under jobs")
	}
	return validateJob(root.Content[1].Content[0])
}

func (configInput) ValidateJob(data []byte, contentType string) error {
	if contentType == "application/json" && !json.Valid(data) {
		return errors.New("invalid Java job JSON")
	}
	job, err := configDocument(data)
	if err != nil {
		return err
	}
	return validateJob(job)
}

func configDocument(data []byte) (*yaml.Node, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if len(data) > 16<<10 || d.Decode(&doc) != nil || len(doc.Content) != 1 ||
		d.Decode(new(yaml.Node)) != io.EOF || !mapping(doc.Content[0]) {
		return nil, errors.New("expected one Java configuration object up to 16 KiB")
	}
	return doc.Content[0], nil
}

func plain(n *yaml.Node) bool    { return n.Anchor == "" && n.Style&yaml.TaggedStyle == 0 }
func mapping(n *yaml.Node) bool  { return plain(n) && n.Kind == yaml.MappingNode && n.Tag == "!!map" }
func sequence(n *yaml.Node) bool { return plain(n) && n.Kind == yaml.SequenceNode && n.Tag == "!!seq" }
func literal(n *yaml.Node, tag, value string) bool {
	return plain(n) && n.Kind == yaml.ScalarNode && n.Tag == tag && n.Value == value
}

func validateJob(job *yaml.Node) error {
	if !mapping(job) {
		return errors.New("expected a Java job object")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(job.Content); i += 2 {
		k, v := job.Content[i], job.Content[i+1]
		if !literal(k, "!!str", k.Value) || seen[k.Value] {
			return errors.New("invalid or duplicate Java job setting")
		}
		seen[k.Value] = true
		switch k.Value {
		case "name":
			if !literal(v, "!!str", "java") {
				return errors.New("the Java job must be named java")
			}
		case "update_every":
			if !literal(v, "!!int", "1") {
				return errors.New("Java requires a one-second collection interval")
			}
		case "live_instrumentation":
			if !literal(v, "!!bool", "true") && !literal(v, "!!bool", "false") {
				return errors.New("live_instrumentation must be true or false")
			}
		case "exclude_uids":
			if !sequence(v) {
				return errUIDs
			}
			ids := make([]uint32, 0, len(v.Content))
			for _, n := range v.Content {
				id, err := strconv.ParseUint(n.Value, 10, 32)
				if err != nil || !literal(n, "!!int", strconv.FormatUint(id, 10)) {
					return errUIDs
				}
				ids = append(ids, uint32(id))
			}
			if _, err := indexUIDs(ids); err != nil {
				return err
			}
		default:
			return errors.New("unsupported Java job setting")
		}
	}
	return nil
}
