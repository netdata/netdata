// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunittest

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// Endpoint describes a collector whose target is one endpoint written under
// one configuration key, as a URL (ownershipunit.URLTarget) or a "host:port"
// address (ownershipunit.AddressTarget).
type Endpoint struct {
	// New returns the TargetIdentity method value of a fresh collector.
	New func() Declare
	// Config is a value of the collector's configuration type, for
	// AssertDecodedKeys.
	Config any
	// Key is the dotted path of the endpoint's key, such as "url" or
	// "address".
	Key string
	// Scheme is the URL scheme the cases use, such as "http"; URLs only.
	Scheme string
	// DefaultPort is the port the collector connects to when the endpoint
	// names none, or 0 when it has none.
	DefaultPort int
	// Default is the endpoint the collector uses when the key is omitted,
	// as its configuration defaults hold it, or "" when it has none. A job
	// that omits the key MUST declare what writing the default declares,
	// often ErrLocalTarget.
	Default string
	// Credentials are the dotted paths of the keys holding credentials or
	// tokens, such as "password"; changing them keeps the target. Each MUST
	// be a key of Config.
	Credentials []string
	// Unit is the unit identifier a shared job writing the suite's base
	// endpoint resolves to: "target:<plugin>:<module>:<hash>". It pins the
	// collector's input as a compatibility contract.
	Unit string
}

// AssertURLTarget checks a collector whose target is the URL under e.Key:
// the declaration is the URL's host and port, credentials, path and query do
// not change it, nor does a secret reference in the user information, a
// local target fails with ownershipunit.ErrLocalTarget and a secret reference
// as the URL falls back to the job name.
func AssertURLTarget(t *testing.T, e Endpoint) {
	t.Helper()
	require.NotEmpty(t, e.Scheme, "Endpoint.Scheme is required for a URL")
	url := func(hostPort, rest string) string { return e.Scheme + "://" + hostPort + rest }
	e.assert(t, endpointCases{
		base:        url("192.0.2.10:8080", "/status"),
		withoutPort: url("192.0.2.10", "/status"),
		same: map[string]string{
			"user information, query and fragment": url("sentinel-user:sentinel-password@192.0.2.10:8080",
				"/status?token=sentinel-token#top"),
			"secret reference in user information": url("sentinel-user:${env+urienc:SENTINEL_PASSWORD}@192.0.2.10:8080",
				"/status"),
			"file reference in user information": url(
				"sentinel-user:${file+urienc:/run/secrets/sentinel}@192.0.2.10:8080", "/status"),
			"path":                     url("192.0.2.10:8080", "/other"),
			"IPv4-mapped IPv6":         url("[::ffff:192.0.2.10]:8080", "/status"),
			"port with a leading zero": url("192.0.2.10:08080", "/status"),
		},
		different: map[string]string{
			"host": url("192.0.2.11:8080", "/status"),
			"port": url("192.0.2.10:8081", "/status"),
		},
		names: map[string]string{
			url("Target.Example.:8080", "/"): "target.example",
			url("[2001:DB8::1]:8080", "/"):   "2001:db8::1",
		},
		local: []string{
			url("localhost:8080", "/"),
			url("127.0.0.1:8080", "/"),
			url("[::1]:8080", "/"),
			url(":8080", "/"),
			url("sentinel-user:${file+urienc:/run/secrets/sentinel}@localhost:8080", "/"),
		},
		reference: "${env:TARGET_URL}",
	})
}

// AssertAddressTarget checks a collector whose target is the "host:port"
// address under e.Key, as AssertURLTarget does for a URL.
func AssertAddressTarget(t *testing.T, e Endpoint) {
	t.Helper()
	e.assert(t, endpointCases{
		base:        "192.0.2.10:8080",
		withoutPort: "192.0.2.10",
		same: map[string]string{
			"IPv4-mapped IPv6":         "[::ffff:192.0.2.10]:8080",
			"port with a leading zero": "192.0.2.10:08080",
			"surrounding spaces":       " 192.0.2.10:8080 ",
		},
		different: map[string]string{
			"host": "192.0.2.11:8080",
			"port": "192.0.2.10:8081",
		},
		names: map[string]string{
			"Target.Example.:8080": "target.example",
			"[2001:DB8::1]:8080":   "2001:db8::1",
		},
		local: []string{
			"localhost:8080",
			"127.0.0.1:8080",
			"[::1]:8080",
			":8080",
			"/run/target.sock",
		},
		reference: "${env:TARGET_ADDRESS}",
	})
}

// endpointCases are the endpoint values a suite writes under the key. Every
// endpoint except local and reference names port 8080, and every one in base,
// same and withoutPort names host 192.0.2.10.
type endpointCases struct {
	base        string
	withoutPort string
	same        map[string]string
	different   map[string]string
	names       map[string]string // endpoint: canonical host
	local       []string
	reference   string
}

func (e Endpoint) assert(t *testing.T, cases endpointCases) {
	t.Helper()
	require.NotNil(t, e.New, "Endpoint.New is required")
	require.NotEmpty(t, e.Key, "Endpoint.Key is required")
	want := func(host, port string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{
			Input: map[string]string{
				ownershipunit.InputHost: host,
				ownershipunit.InputPort: port,
			},
		}
	}
	baseline := want("192.0.2.10", "8080")

	t.Run("unit", func(t *testing.T) {
		parts := strings.SplitN(e.Unit, ":", 4)
		require.Len(t, parts, 4, "Endpoint.Unit is target:<plugin>:<module>:<hash>")
		require.Equal(t, ownershipunit.TypeTarget, parts[0])
		identity := e.declare(t, cases.base, nil)
		unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
			Plugin: parts[1],
			Module: parts[2],
			Name:   "job",
			Option: &ownershipunit.Option{Enabled: new(true)},
		}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
		require.NoError(t, err)
		require.True(t, shared)
		assert.Equal(t, e.Unit, unit.ID)
	})

	t.Run("target", func(t *testing.T) {
		assert.Equal(t, baseline, e.declare(t, cases.base, nil))
	})
	t.Run("sources", func(t *testing.T) {
		config := e.config(cases.base, e.credentials())
		fromYAML, err := FromYAML(t, e.New(), marshal(t, yaml.Marshal, config))
		require.NoError(t, err)
		fromJSON, err := FromJSON(t, e.New(), marshal(t, json.Marshal, config))
		require.NoError(t, err)
		assert.Equal(t, baseline, fromYAML)
		assert.Equal(t, fromYAML, fromJSON)
	})
	t.Run("credentials", func(t *testing.T) {
		assert.Equal(t, baseline, e.declare(t, cases.base, e.credentials()))
	})
	for name, value := range cases.same {
		t.Run("same/"+name, func(t *testing.T) {
			assert.Equal(t, baseline, e.declare(t, value, nil))
		})
	}
	for name, value := range cases.different {
		t.Run("different/"+name, func(t *testing.T) {
			assert.NotEqual(t, baseline, e.declare(t, value, nil))
		})
	}
	t.Run("default port", func(t *testing.T) {
		port := ""
		if e.DefaultPort > 0 {
			port = strconv.Itoa(e.DefaultPort)
		}
		assert.Equal(t, want("192.0.2.10", port), e.declare(t, cases.withoutPort, nil))
	})
	for value, host := range cases.names {
		t.Run("canonical host/"+host, func(t *testing.T) {
			assert.Equal(t, want(host, "8080"), e.declare(t, value, nil))
		})
	}
	for _, value := range cases.local {
		t.Run("local/"+value, func(t *testing.T) {
			identity, err := FromYAML(t, e.New(), marshal(t, yaml.Marshal, e.config(value, nil)))
			require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
			assert.Zero(t, identity)
		})
	}
	t.Run("omitted key declares the default", func(t *testing.T) {
		omitted, omittedErr := FromYAML(t, e.New(), "{}\n")
		written, writtenErr := FromYAML(t, e.New(), marshal(t, yaml.Marshal, e.config(e.Default, nil)))
		assert.Equal(t, written, omitted)
		assert.Equal(t, writtenErr, omittedErr)
	})
	t.Run("reference falls back to the job name", func(t *testing.T) {
		assert.Zero(t, e.declare(t, cases.reference, nil))
	})
	t.Run("decoded keys", func(t *testing.T) {
		require.NotNil(t, e.Config, "Endpoint.Config is required")
		AssertDecodedKeys(t, e.New(), e.Config)
		known := yamlKeys(reflect.TypeOf(e.Config), "", true)
		for _, key := range e.Credentials {
			assert.Truef(t, slices.Contains(known, key), "credential key %q is not a configuration key", key)
		}
	})
}

// declare runs the declaration over a job file that writes value under the
// key, and the extra keys, and requires it to succeed.
func (e Endpoint) declare(t *testing.T, value string, extra map[string]any) ownershipunit.TargetIdentity {
	t.Helper()
	identity, err := FromYAML(t, e.New(), marshal(t, yaml.Marshal, e.config(value, extra)))
	require.NoError(t, err)
	for _, v := range identity.Input {
		require.NotContains(t, v, "sentinel", "a credential is part of the identity")
	}
	return identity
}

func (e Endpoint) credentials() map[string]any {
	values := make(map[string]any, len(e.Credentials))
	for _, key := range e.Credentials {
		values[key] = "sentinel-" + strings.ReplaceAll(key, ".", "-")
	}
	return values
}

// config returns a job configuration writing value under the key and each
// extra value under its dotted key.
func (e Endpoint) config(value string, extra map[string]any) map[string]any {
	config := map[string]any{}
	values := maps.Clone(extra)
	if values == nil {
		values = map[string]any{}
	}
	values[e.Key] = value
	for key, v := range values {
		setPath(config, key, v)
	}
	return config
}

func setPath(config map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	for _, part := range parts[:len(parts)-1] {
		next, ok := config[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			config[part] = next
		}
		config = next
	}
	config[parts[len(parts)-1]] = value
}

func marshal(t *testing.T, encode func(any) ([]byte, error), v any) string {
	t.Helper()
	b, err := encode(v)
	require.NoError(t, err)
	return string(b)
}
