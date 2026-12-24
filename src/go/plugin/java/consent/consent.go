// SPDX-License-Identifier: GPL-3.0-or-later

// Package consent reads the one host policy shared by java.plugin and nd-java-monitor.
// Job configuration and the environment can never grant permission to attach.
package consent

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"gopkg.in/yaml.v3"
)

const maxSize = 16 << 10

type Policy struct {
	Enabled  bool
	excluded map[uint32]bool
}

func (p Policy) Allows(uid uint32) bool { return p.Enabled && !p.excluded[uid] }

var errInvalid = errors.New("invalid Java activation policy")

func Read() (Policy, error) {
	dir := buildinfo.UserConfigDir
	if !filepath.IsAbs(dir) {
		return Policy{}, errInvalid
	}
	path := filepath.Join(dir, "java-activation.conf")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return Policy{}, nil
	}
	if err != nil || !trusted(info) {
		return Policy{}, errInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return Policy{}, errInvalid
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !trusted(opened) {
		return Policy{}, errInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize {
		return Policy{}, errInvalid
	}
	return parse(data)
}

// Require literal, unambiguous fields. In particular, a null exclusion list,
// aliases, repeated keys or a second YAML document invalidate the whole grant.
func parse(data []byte) (Policy, error) {
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if d.Decode(&doc) != nil || len(doc.Content) != 1 || d.Decode(new(yaml.Node)) != io.EOF {
		return Policy{}, errInvalid
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || root.Tag != "!!map" {
		return Policy{}, errInvalid
	}
	p := Policy{excluded: make(map[uint32]bool)}
	seen := make(map[string]bool)
	for i := 0; i < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Tag != "!!str" || k.Kind != yaml.ScalarNode || seen[k.Value] || k.Anchor != "" || v.Anchor != "" {
			return Policy{}, errInvalid
		}
		seen[k.Value] = true
		switch k.Value {
		case "activation":
			if v.Kind != yaml.ScalarNode || v.Tag != "!!str" || (v.Value != "off" && v.Value != "live") {
				return Policy{}, errInvalid
			}
			p.Enabled = v.Value == "live"
		case "exclude_uids":
			if v.Kind != yaml.SequenceNode || v.Tag != "!!seq" {
				return Policy{}, errInvalid
			}
			for _, n := range v.Content {
				id, err := strconv.ParseUint(n.Value, 10, 32)
				if n.Kind != yaml.ScalarNode || n.Tag != "!!int" || n.Anchor != "" || err != nil || id == 0 || id == 1<<32-1 || n.Value != strconv.FormatUint(id, 10) || p.excluded[uint32(id)] {
					return Policy{}, errInvalid
				}
				p.excluded[uint32(id)] = true
			}
		default:
			return Policy{}, errInvalid
		}
	}
	if !seen["activation"] {
		return Policy{}, errInvalid
	}
	return p, nil
}
