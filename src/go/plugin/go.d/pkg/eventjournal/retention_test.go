// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const testDefaultMaxSize = uint64(10 * 1000 * 1000 * 1000)

func TestParseSize(t *testing.T) {
	tests := map[string]struct {
		input   string
		want    uint64
		wantErr bool
	}{
		"10GB":         {input: "10GB", want: 10 * bytesPerGB},
		"1GB":          {input: "1GB", want: bytesPerGB},
		"100MB":        {input: "100MB", want: 100 * bytesPerMB},
		"5MB":          {input: "5MB", want: 5 * bytesPerMB},
		"200MB":        {input: "200MB", want: 200 * bytesPerMB},
		"1KB":          {input: "1KB", want: bytesPerKB},
		"512B":         {input: "512B", want: 512},
		"1024":         {input: "1024", want: 1024},
		"float_gb":     {input: "1.5GB", want: uint64(1.5 * bytesPerGB)},
		"float_mb":     {input: "0.5MB", want: uint64(0.5 * bytesPerMB)},
		"lowercase_gb": {input: "10gb", want: 10 * bytesPerGB},
		"lowercase_mb": {input: "100mb", want: 100 * bytesPerMB},
		"mixedcase_gb": {input: "10Gb", want: 10 * bytesPerGB},
		"mixedcase_mb": {input: "100Mb", want: 100 * bytesPerMB},
		"mixedcase_kb": {input: "64Kb", want: 64 * bytesPerKB},
		"empty":        {input: "", wantErr: true},
		"null":         {input: "null", wantErr: true},
		"garbage":      {input: "xyz", wantErr: true},
		"negative":     {input: "-1GB", wantErr: true},
		"largest_gb":   {input: "17179869183GB", want: 17179869183 * bytesPerGB},
		"overflow_gb":  {input: "17179869184GB", wantErr: true},
		"overflow":     {input: "99999999999999999999GB", wantErr: true},
		"nan":          {input: "NaN", wantErr: true},
		"nan_gb":       {input: "nanGB", wantErr: true},
		"inf":          {input: "Inf", wantErr: true},
		"infinity_mb":  {input: "+InfinityMB", wantErr: true},
		"negative_inf": {input: "-Inf", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseSize(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseDuration(t *testing.T) {
	tests := map[string]struct {
		input   string
		want    time.Duration
		wantErr bool
	}{
		"1h":                           {input: "1h", want: time.Hour},
		"30m":                          {input: "30m", want: 30 * time.Minute},
		"90s":                          {input: "90s", want: 90 * time.Second},
		"1h30m":                        {input: "1h30m", want: time.Hour + 30*time.Minute},
		"7d":                           {input: "7d", want: 7 * 24 * time.Hour},
		"30d":                          {input: "30d", want: 30 * 24 * time.Hour},
		"1w":                           {input: "1w", want: 7 * 24 * time.Hour},
		"0":                            {input: "0", want: 0},
		"empty":                        {input: "", wantErr: true},
		"null":                         {input: "null", wantErr: true},
		"garbage":                      {input: "xyz", wantErr: true},
		"negative":                     {input: "-1h", wantErr: true},
		"largest_w":                    {input: "15250w", want: 15250 * 7 * 24 * time.Hour},
		"overflow_d":                   {input: "106752d", wantErr: true},
		"overflow_h":                   {input: "3000000h", wantErr: true},
		"overflow_total":               {input: "15250w1w", wantErr: true},
		"overflow_total_back_in_range": {input: "15250w15250w-15250w", wantErr: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseDuration(tc.input)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRetentionValidate(t *testing.T) {
	tests := map[string]struct {
		rc      retention
		wantErr string
	}{
		"defaults": {
			rc: retention{
				maxSize: new(testDefaultMaxSize),
			},
		},
		"all unset": {
			rc: retention{},
		},
		"zero max size": {
			rc: retention{
				maxSize: new(uint64(0)),
			},
			wantErr: "retention.max_size must be null or positive",
		},
		"negative max duration": {
			rc: retention{
				maxSize:     new(testDefaultMaxSize),
				maxDuration: new(-1 * time.Second),
			},
			wantErr: "retention.max_duration must be null or positive",
		},
		"max duration below one second": {
			rc: retention{
				maxSize:     new(testDefaultMaxSize),
				maxDuration: new(500 * time.Millisecond),
			},
			wantErr: "retention.max_duration must be at least 1s",
		},
		"zero rotation size": {
			rc: retention{
				rotateSize: new(uint64(0)),
			},
			wantErr: "retention.rotation_size must be null or positive",
		},
		"zero rotation duration": {
			rc: retention{
				maxSize:   new(testDefaultMaxSize),
				rotateDur: new(time.Duration(0)),
			},
		},
		"negative rotation duration": {
			rc: retention{
				maxSize:   new(testDefaultMaxSize),
				rotateDur: new(-1 * time.Hour),
			},
			wantErr: "retention.rotation_duration must be zero or positive",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := tc.rc.validate()
			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestRetentionEffectiveRotateSize(t *testing.T) {
	tests := map[string]struct {
		rc   retention
		want uint64
	}{
		"10GB is capped at 200MB": {
			rc: retention{
				maxSize: new(uint64(10 * bytesPerGB)),
			},
			want: 200 * bytesPerMB,
		},
		"1GB is a twentieth": {
			rc: retention{
				maxSize: new(uint64(bytesPerGB)),
			},
			want: bytesPerGB / 20,
		},
		"100GB is capped at 200MB": {
			rc: retention{
				maxSize: new(uint64(100 * bytesPerGB)),
			},
			want: 200 * bytesPerMB,
		},
		"unset max size uses the default": {
			rc: retention{
				defaultMaxSize: testDefaultMaxSize,
			},
			want: 200 * bytesPerMB,
		},
		"explicit rotation size wins": {
			rc: retention{
				maxSize:    new(uint64(10 * bytesPerGB)),
				rotateSize: new(uint64(100 * bytesPerMB)),
			},
			want: 100 * bytesPerMB,
		},
		"200MB is a twentieth": {
			rc: retention{
				maxSize: new(uint64(200 * bytesPerMB)),
			},
			want: 200 * bytesPerMB / 20,
		},
		"small sizes are raised to 5MB": {
			rc: retention{
				maxSize: new(uint64(50 * bytesPerMB)),
			},
			want: 5 * bytesPerMB,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.rc.effectiveRotateSize())
		})
	}
}

// Size-based eviction cannot be disabled: every way an operator can write an empty or null max_size, in a YAML job
// file or a JSON DynCfg payload, decodes to the consumer's default.
func TestRetentionConfigDecodedNullMaxSizeUsesDefault(t *testing.T) {
	tests := map[string]struct {
		yaml string
		json string
	}{
		"yaml omitted":       {yaml: "max_duration: 7d\n"},
		"yaml null":          {yaml: "max_size: null\n"},
		"yaml tilde":         {yaml: "max_size: ~\n"},
		"yaml no value":      {yaml: "max_size:\n"},
		"yaml empty string":  {yaml: "max_size: \"\"\n"},
		"yaml null string":   {yaml: "max_size: \"null\"\n"},
		"json omitted":       {json: `{"max_duration":"7d"}`},
		"json null":          {json: `{"max_size":null}`},
		"json empty string":  {json: `{"max_size":""}`},
		"json null string":   {json: `{"max_size":"null"}`},
		"json all null keys": {json: `{"max_size":null,"max_duration":null,"rotation_size":null}`},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var cfg RetentionConfig
			if tc.yaml != "" {
				require.NoError(t, yaml.Unmarshal([]byte(tc.yaml), &cfg))
			} else {
				require.NoError(t, json.Unmarshal([]byte(tc.json), &cfg))
			}

			policy, err := cfg.Policy(testDefaultMaxSize)
			require.NoError(t, err)
			assert.Equal(t, testDefaultMaxSize, policy.MaxSize)
			assert.Equal(t, uint64(200*bytesPerMB), policy.RotationSize)
		})
	}
}

func TestRetentionConfigPolicy(t *testing.T) {
	tests := map[string]struct {
		cfg     RetentionConfig
		want    Policy
		wantErr string
	}{
		"omitted block uses the default max size": {
			cfg: RetentionConfig{},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"explicit sizes": {
			cfg: RetentionConfig{
				MaxSize:      new("1GB"),
				RotationSize: new("10MB"),
			},
			want: Policy{
				MaxSize:      bytesPerGB,
				RotationSize: 10 * bytesPerMB,
			},
		},
		// A null or empty max_size does not disable size eviction: it applies the consumer's default.
		"null max size uses the default": {
			cfg: RetentionConfig{
				MaxSize: new("null"),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"empty max size uses the default": {
			cfg: RetentionConfig{
				MaxSize: new(""),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"max duration": {
			cfg: RetentionConfig{
				MaxDuration: new("7d"),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				MaxDuration:  7 * 24 * time.Hour,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"null max duration": {
			cfg: RetentionConfig{
				MaxDuration: new("null"),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"null rotation size derives it": {
			cfg: RetentionConfig{
				MaxSize:      new("1GB"),
				RotationSize: new("null"),
			},
			want: Policy{
				MaxSize:      bytesPerGB,
				RotationSize: bytesPerGB / 20,
			},
		},
		"rotation duration": {
			cfg: RetentionConfig{
				RotationDuration: new("1h"),
			},
			want: Policy{
				MaxSize:          testDefaultMaxSize,
				RotationSize:     200 * bytesPerMB,
				RotationDuration: time.Hour,
			},
		},
		"zero rotation duration disables it": {
			cfg: RetentionConfig{
				RotationDuration: new("0"),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"null rotation duration disables it": {
			cfg: RetentionConfig{
				RotationDuration: new("null"),
			},
			want: Policy{
				MaxSize:      testDefaultMaxSize,
				RotationSize: 200 * bytesPerMB,
			},
		},
		"invalid max size": {
			cfg: RetentionConfig{
				MaxSize:          new("xyz"),
				RotationDuration: new("1h"),
			},
			wantErr: `retention.max_size: invalid size "xyz": strconv.ParseFloat: parsing "xyz": invalid syntax`,
		},
		"zero max size": {
			cfg: RetentionConfig{
				MaxSize: new("0"),
			},
			wantErr: "retention.max_size must be null or positive",
		},
		"invalid max duration": {
			cfg: RetentionConfig{
				MaxDuration: new("forever"),
			},
			wantErr: `retention.max_duration: invalid duration "forever": expected number at "forever"`,
		},
		"max duration below one second": {
			cfg: RetentionConfig{
				MaxDuration: new("500ms"),
			},
			wantErr: "retention.max_duration must be at least 1s",
		},
		"zero rotation size": {
			cfg: RetentionConfig{
				RotationSize: new("0B"),
			},
			wantErr: "retention.rotation_size must be null or positive",
		},
		"invalid rotation duration": {
			cfg: RetentionConfig{
				RotationDuration: new("xyz"),
			},
			wantErr: `retention.rotation_duration: invalid duration "xyz": expected number at "xyz"`,
		},
		"negative rotation duration": {
			cfg: RetentionConfig{
				RotationDuration: new("-1h"),
			},
			wantErr: `retention.rotation_duration: negative duration: "-1h"`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := tc.cfg.Policy(testDefaultMaxSize)
			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
