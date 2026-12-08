// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	minRotationSize = uint64(5 * 1024 * 1024)   // 5 MB
	maxRotationSize = uint64(200 * 1024 * 1024) // 200 MB
	rotationSizeDiv = 20
	bytesPerKB      = 1024
	bytesPerMB      = 1024 * 1024
	bytesPerGB      = 1024 * 1024 * 1024
)

// RetentionScope selects how a dedicated stream is named and which files its policy covers.
type RetentionScope uint8

const (
	// OwnerRetention uses strict active naming and applies one policy across all machine IDs.
	OwnerRetention RetentionScope = iota
	// MachineRetention preserves the SDK's legacy chain naming and current-machine policy.
	MachineRetention
)

// RetentionConfig is the user-facing `retention` option block of a stream. Sizes accept B, KB, MB and GB suffixes in
// binary units; durations accept Go durations plus d (day) and w (week) units.
type RetentionConfig struct {
	// MaxSize is the total size of the stream's journal files. Omitted, null or empty means the consumer's default:
	// size-based eviction cannot be disabled.
	MaxSize *string `yaml:"max_size,omitempty"          json:"max_size"`
	// MaxDuration is the age after which whole journal files are deleted. Omitted or null disables it.
	MaxDuration *string `yaml:"max_duration,omitempty"      json:"max_duration"`
	// RotationSize is the size of one journal file. Omitted or null derives it from MaxSize.
	RotationSize *string `yaml:"rotation_size,omitempty"     json:"rotation_size"`
	// RotationDuration is the age after which the active file rotates. Omitted, null or 0 disables it.
	RotationDuration *string `yaml:"rotation_duration,omitempty" json:"rotation_duration"`
}

// Policy is the effective retention and rotation policy of one stream. Zero values disable the limit.
type Policy struct {
	MaxSize          uint64
	MaxDuration      time.Duration
	RotationSize     uint64
	RotationDuration time.Duration
}

// Policy parses and validates the block. defaultMaxSize is the consumer's max_size default in bytes and MUST be
// positive; it also applies when max_size is "null" or empty, so size-based eviction stays on.
func (c RetentionConfig) Policy(defaultMaxSize uint64) (Policy, error) {
	p := Policy{MaxSize: defaultMaxSize}
	var err error
	maxSize, maxSizeSet := retentionValue(c.MaxSize)
	if maxSizeSet {
		p.MaxSize, err = parseSize(maxSize)
		if err != nil {
			return Policy{}, fmt.Errorf("retention.max_size: %w", err)
		}
	}
	if input, set := retentionValue(c.MaxDuration); set {
		p.MaxDuration, err = parseDuration(input)
		if err != nil {
			return Policy{}, fmt.Errorf("retention.max_duration: %w", err)
		}
	}
	rotationSize, rotationSizeSet := retentionValue(c.RotationSize)
	if rotationSizeSet {
		p.RotationSize, err = parseSize(rotationSize)
		if err != nil {
			return Policy{}, fmt.Errorf("retention.rotation_size: %w", err)
		}
	}
	if input, set := retentionValue(c.RotationDuration); set {
		p.RotationDuration, err = parseDuration(input)
		if err != nil {
			return Policy{}, fmt.Errorf("retention.rotation_duration: %w", err)
		}
	}

	// Report parsing errors before rejecting parsed values, in field order.
	if p.MaxSize == 0 && (c.MaxSize == nil || maxSizeSet) {
		return Policy{}, errors.New("retention.max_size must be null or positive")
	}
	if p.MaxDuration > 0 && p.MaxDuration < time.Second {
		return Policy{}, errors.New("retention.max_duration must be at least 1s")
	}
	if rotationSizeSet {
		if p.RotationSize == 0 {
			return Policy{}, errors.New("retention.rotation_size must be null or positive")
		}
	} else {
		p.RotationSize = defaultRotationSize(p.MaxSize)
	}
	return p, nil
}

func defaultRotationSize(maxSize uint64) uint64 {
	return min(max(maxSize/rotationSizeDiv, minRotationSize), maxRotationSize)
}

func retentionValue(input *string) (string, bool) {
	if input == nil || *input == "" || *input == "null" {
		return "", false
	}
	return *input, true
}

func parseSize(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	input := s
	if s == "" {
		return 0, errors.New("empty size string")
	}
	if strings.EqualFold(s, "null") || strings.EqualFold(s, "none") {
		return 0, fmt.Errorf("not a size: %q", s)
	}

	var mult uint64 = 1
	upper := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(upper, "GB"):
		mult = bytesPerGB
		s = s[:len(s)-2]
	case strings.HasSuffix(upper, "MB"):
		mult = bytesPerMB
		s = s[:len(s)-2]
	case strings.HasSuffix(upper, "KB"):
		mult = bytesPerKB
		s = s[:len(s)-2]
	case strings.HasSuffix(upper, "B"):
		mult = 1
		s = s[:len(s)-1]
	}

	s = strings.TrimSpace(s)
	val, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	if val < 0 {
		return 0, fmt.Errorf("negative size: %q", s)
	}
	// Converting a float64 that uint64 cannot hold is platform-dependent in Go, so reject it.
	size := val * float64(mult)
	if size >= maxSizeBytes {
		return 0, fmt.Errorf("size %q is out of range", input)
	}
	return uint64(size), nil
}

// maxSizeBytes is 2^64, the first float64 value above the uint64 range.
const maxSizeBytes = 0x1p64

func parseDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, errors.New("empty duration string")
	}
	if strings.EqualFold(s, "null") || strings.EqualFold(s, "none") {
		return 0, fmt.Errorf("not a duration: %q", s)
	}
	if s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err == nil {
		if d < 0 {
			return 0, fmt.Errorf("negative duration: %q", s)
		}
		return d, nil
	}
	d, err = parseComplexDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("negative duration: %q", s)
	}
	return d, nil
}

func parseComplexDuration(s string) (time.Duration, error) {
	var total time.Duration
	rest := s
	for len(rest) > 0 {
		numEnd := 0
		for numEnd < len(rest) && (rest[numEnd] == '.' || rest[numEnd] == '-' || (rest[numEnd] >= '0' && rest[numEnd] <= '9')) {
			numEnd++
		}
		if numEnd == 0 {
			return 0, fmt.Errorf("invalid duration %q: expected number at %q", s, rest)
		}
		numStr := rest[:numEnd]
		rest = rest[numEnd:]

		unitEnd := 0
		for unitEnd < len(rest) && unicode.IsLetter(rune(rest[unitEnd])) {
			unitEnd++
		}
		if unitEnd == 0 {
			return 0, fmt.Errorf("invalid duration %q: expected unit after %q", s, numStr)
		}
		unitStr := rest[:unitEnd]
		rest = rest[unitEnd:]

		var unit time.Duration
		switch strings.ToLower(unitStr) {
		case "ns":
			unit = time.Nanosecond
		case "us", "µs":
			unit = time.Microsecond
		case "ms":
			unit = time.Millisecond
		case "s":
			unit = time.Second
		case "m":
			unit = time.Minute
		case "h":
			unit = time.Hour
		case "d":
			unit = 24 * time.Hour
		case "w":
			unit = 7 * 24 * time.Hour
		default:
			return 0, fmt.Errorf("invalid duration %q: unknown unit %q", s, unitStr)
		}

		val, err := strconv.ParseFloat(numStr, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		// Converting a float64 that time.Duration cannot hold is platform-dependent in Go, and the sum can wrap,
		// so reject both, as time.ParseDuration does.
		term := val * float64(unit)
		if term < math.MinInt64 || term >= maxDurationNanos {
			return 0, fmt.Errorf("invalid duration %q: out of range", s)
		}
		d := time.Duration(term)
		if (d > 0 && total > math.MaxInt64-d) || (d < 0 && total < math.MinInt64-d) {
			return 0, fmt.Errorf("invalid duration %q: out of range", s)
		}
		total += d
	}
	return total, nil
}

// maxDurationNanos is 2^63, the first float64 value above the time.Duration range.
const maxDurationNanos = 0x1p63
