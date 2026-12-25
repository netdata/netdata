// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

func TestNewClient_TLS(t *testing.T) {
	for name, tc := range map[string]struct {
		config         Config
		wantTLS        bool
		wantServerName string
	}{
		"redis address": {
			config: Config{
				Address: "redis://pika.example:9221",
			},
		},
		"redis address with a TLS option": {
			config: Config{
				Address: "redis://pika.example:9221",
				TLSConfig: tlscfg.TLSConfig{
					InsecureSkipVerify: true,
				},
			},
			wantTLS: true,
		},
		"rediss address": {
			config: Config{
				Address: "rediss://pika.example:9221",
			},
			wantTLS:        true,
			wantServerName: "pika.example",
		},
		"rediss address with a TLS option": {
			config: Config{
				Address: "rediss://pika.example:9221",
				TLSConfig: tlscfg.TLSConfig{
					InsecureSkipVerify: true,
				},
			},
			wantTLS:        true,
			wantServerName: "pika.example",
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, err := newClient(t.Context(), tc.config)
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			tlsConfig := client.Options().TLSConfig
			require.Equal(t, tc.wantTLS, tlsConfig != nil)
			if tc.wantTLS {
				assert.Equal(t, tc.wantServerName, tlsConfig.ServerName)
				assert.Equal(t, tc.config.InsecureSkipVerify, tlsConfig.InsecureSkipVerify)
			}
		})
	}
}

func TestNewClient_Timeout(t *testing.T) {
	const timeout = 3 * time.Second

	client, err := newClient(t.Context(), Config{
		Address: "redis://127.0.0.1:9221",
		Timeout: confopt.Duration(timeout),
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	opts := client.Options()
	assert.Equal(t, []time.Duration{timeout, timeout, timeout},
		[]time.Duration{opts.DialTimeout, opts.ReadTimeout, opts.WriteTimeout})
}

func TestNewClient_InvalidAddress(t *testing.T) {
	for name, address := range map[string]string{
		"no scheme":                      "127.0.0.1:9221",
		"another scheme":                 "http://127.0.0.1:9221",
		"password with a percent sign":   "redis://:pa%ss@127.0.0.1:9221",
		"password with a slash":          "redis://:pa/ss@127.0.0.1:9221",
		"password of digits and a slash": "redis://:12/34@127.0.0.1:9221",
		"password of digits and a hash":  "redis://:12#34@127.0.0.1:9221",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newClient(t.Context(), Config{
				Address: address,
			})
			assert.Equal(t, errInvalidAddress, err)
		})
	}
}
