// SPDX-License-Identifier: GPL-3.0-or-later

package tensorust_research

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Config struct {
	Vnode       string `yaml:"vnode,omitempty" json:"vnode"`
	UpdateEvery int    `yaml:"update_every,omitempty" json:"update_every"`
	Source      string `yaml:"source" json:"source"`
	Keywords    string `yaml:"keywords,omitempty" json:"keywords"`
	Location    string `yaml:"location,omitempty" json:"location"`
	Target      string `yaml:"target,omitempty" json:"target"`
}

func publicField(value string, max int) bool {
	return strings.TrimSpace(value) != "" && utf8.ValidString(value) &&
		utf8.RuneCountInString(value) <= max && !strings.ContainsFunc(value, unicode.IsControl)
}

func (c *Collector) validateConfig() error {
	switch c.Source {
	case "linkedin-jobs":
		if !publicField(c.Keywords, 100) || !publicField(c.Location, 100) {
			return errors.New("provide public keywords and location, up to 100 characters each")
		}
	case "instagram-posts":
		if !publicField(c.Target, 350) {
			return errors.New("provide a public Instagram username or profile URL")
		}
	default:
		return errors.New("source must be linkedin-jobs or instagram-posts")
	}
	return nil
}
