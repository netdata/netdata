// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"errors"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// Config is the bind job configuration. PermitView has no omitempty: an empty
// value selects no views, so it is kept rather than replaced by the default.
type Config struct {
	Vnode              string `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int    `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int    `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	web.HTTPConfig     `       yaml:",inline"                       json:""`
	PermitView         string `yaml:"permit_view"                   json:"permit_view"`
}

func defaultConfig() Config {
	return Config{
		HTTPConfig: web.HTTPConfig{
			RequestConfig: web.RequestConfig{
				URL: "http://127.0.0.1:8653/json/v1",
			},
			ClientConfig: web.ClientConfig{
				Timeout: confopt.Duration(time.Second),
			},
		},
		PermitView: "!_bind *",
	}
}

// statsReaderForURL validates the statistics channel URL and returns the reader
// of the format its path names. The collector appends /server to that path.
func (c Config) statsReaderForURL() (statsReader, error) {
	u, err := web.ParseURL(c.URL)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("the URL must start with 'http://' or 'https://' followed by the host")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the URL must not have a query or fragment")
	}

	path := strings.TrimSuffix(u.Path, "/")
	switch {
	case strings.HasSuffix(path, "/json/v1"):
		return readJSONStats, nil
	case strings.HasSuffix(path, "/xml/v3"):
		return readXMLStats, nil
	default:
		return nil, errors.New("the URL path must end in /json/v1 or /xml/v3")
	}
}
