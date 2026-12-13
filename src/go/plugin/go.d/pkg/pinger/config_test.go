// SPDX-License-Identifier: GPL-3.0-or-later

package pinger

import (
	"runtime"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewClient_DefaultsAnalysisConfig(t *testing.T) {
	c, err := newClient(Config{
		Probe: ProbeConfig{
			Packets:  1,
			Interval: confopt.Duration(time.Millisecond),
			Timeout:  time.Second,
		},
	}, logger.NewWithWriter(nil), &fakeRunner{})
	require.NoError(t, err)

	assert.Equal(t, defaultJitterEWMASamples, c.cfg.Analysis.JitterEWMASamples)
	assert.Equal(t, defaultJitterSMAWindow, c.cfg.Analysis.JitterSMAWindow)
}

func TestNewClient_ValidatesConfig(t *testing.T) {
	tests := map[string]Config{
		"packets": {
			Probe: ProbeConfig{
				Packets:  0,
				Interval: confopt.Duration(time.Millisecond),
				Timeout:  time.Second,
			},
		},
		"interval": {
			Probe: ProbeConfig{
				Packets: 1,
				Timeout: time.Second,
			},
		},
		"timeout": {
			Probe: ProbeConfig{
				Packets:  1,
				Interval: confopt.Duration(time.Millisecond),
			},
		},
	}

	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := newClient(cfg, logger.NewWithWriter(nil), &fakeRunner{})
			assert.Error(t, err)
		})
	}
}

func TestNewClient_ValidatesEchoConfig(t *testing.T) {
	tests := map[string]struct {
		echo    EchoConfig
		wantErr string
	}{
		"below the pro-bing minimum": {echo: EchoConfig{PayloadSize: DefaultPayloadSize - 1}, wantErr: "payload_size"},
		"pro-bing minimum":           {echo: EchoConfig{PayloadSize: DefaultPayloadSize}},
		"largest IPv4 payload":       {echo: EchoConfig{PayloadSize: maxPayloadSize}},
		"above the largest IPv4":     {echo: EchoConfig{PayloadSize: maxPayloadSize + 1}, wantErr: "payload_size"},
		"do not fragment":            {echo: EchoConfig{PayloadSize: 8972, DoNotFragment: true}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := Config{
				Probe: ProbeConfig{
					Packets:  1,
					Interval: confopt.Duration(time.Millisecond),
					Timeout:  time.Second,
				},
				Echo: &tc.echo,
			}
			if tc.echo.DoNotFragment && runtime.GOOS != "linux" {
				tc.wantErr = "do_not_fragment is supported only on Linux"
			}

			_, err := newClient(cfg, logger.NewWithWriter(nil), &fakeRunner{})

			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNewClient_RequiresRunner(t *testing.T) {
	_, err := newClient(Config{
		Probe: ProbeConfig{
			Packets:  1,
			Interval: confopt.Duration(time.Millisecond),
			Timeout:  time.Second,
		},
	}, logger.NewWithWriter(nil), nil)
	require.Error(t, err)
}
