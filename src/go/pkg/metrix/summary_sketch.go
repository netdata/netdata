// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"hash/fnv"
	"math"
	"slices"
)

const initialSummaryReservoirCapacity = 64

// summaryQuantileSketch keeps bounded-memory approximate quantiles.
// It uses reservoir sampling, which is deterministic per series key seed.
type summaryQuantileSketch struct {
	capacity int
	count    uint64
	rng      uint64
	values   []SampleValue
	// sorted holds the values of the reservoir in ascending order while sortedValid
	// is set. The first quantiles call builds it and observe keeps it current
	// afterwards, so a sketch read after every observation does not re-sort its
	// reservoir, and a sketch never read pays nothing for it.
	sorted      []SampleValue
	sortedValid bool
}

func newSummaryQuantileSketch(capacity int, seed uint64) *summaryQuantileSketch {
	if capacity <= 0 {
		capacity = defaultSummaryReservoirSize
	}
	if seed == 0 {
		seed = 1
	}
	initCap := min(capacity, initialSummaryReservoirCapacity)
	return &summaryQuantileSketch{
		capacity: capacity,
		rng:      seed,
		values:   make([]SampleValue, 0, initCap),
	}
}

func (s *summaryQuantileSketch) clone() *summaryQuantileSketch {
	if s == nil {
		return nil
	}
	cp := *s
	cp.values = append([]SampleValue(nil), s.values...)
	cp.sorted = nil
	cp.sortedValid = false
	return &cp
}

// observe adds one sample. v MUST be finite (callers check it with mustFiniteSample):
// keeping sorted current relies on a total order of the samples.
func (s *summaryQuantileSketch) observe(v SampleValue) {
	// Not safe for concurrent use. Callers must hold the owning store mutex.
	s.count++
	if len(s.values) < s.capacity {
		s.values = append(s.values, v)
		if s.sortedValid {
			at, _ := slices.BinarySearch(s.sorted, v)
			s.sorted = slices.Insert(s.sorted, at, v)
		}
		return
	}

	j := s.next() % s.count
	if j < uint64(s.capacity) {
		if s.sortedValid {
			s.replaceSorted(s.values[j], v)
		}
		s.values[j] = v
	}
}

// replaceSorted replaces one occurrence of old with v in sorted, shifting only the
// elements between the two positions.
func (s *summaryQuantileSketch) replaceSorted(old, v SampleValue) {
	from, _ := slices.BinarySearch(s.sorted, old)
	// -0 and +0 compare equal: remove the one with the bit pattern of old, so sorted
	// keeps exactly the values of the reservoir.
	for i := from; i < len(s.sorted) && s.sorted[i] == old; i++ {
		if math.Float64bits(s.sorted[i]) == math.Float64bits(old) {
			from = i
			break
		}
	}
	if v >= old {
		shift, _ := slices.BinarySearch(s.sorted[from+1:], v)
		copy(s.sorted[from:], s.sorted[from+1:from+1+shift])
		s.sorted[from+shift] = v
		return
	}
	to, _ := slices.BinarySearch(s.sorted[:from], v)
	copy(s.sorted[to+1:from+1], s.sorted[to:from])
	s.sorted[to] = v
}

func (s *summaryQuantileSketch) quantiles(targets []float64) []SampleValue {
	if len(targets) == 0 {
		return nil
	}

	out := make([]SampleValue, len(targets))
	if len(s.values) == 0 {
		for i := range out {
			out[i] = math.NaN()
		}
		return out
	}

	if !s.sortedValid {
		s.sorted = growCopy(s.sorted, s.values)
		slices.Sort(s.sorted)
		s.sortedValid = true
	}
	for i, q := range targets {
		out[i] = sampleQuantileLinear(s.sorted, q)
	}
	return out
}

func (s *summaryQuantileSketch) next() uint64 {
	x := s.rng
	x ^= x << 13
	x ^= x >> 7
	x ^= x << 17
	s.rng = x
	return x
}

func growCopy(dst, src []SampleValue) []SampleValue {
	if cap(dst) < len(src) {
		dst = make([]SampleValue, len(src))
	} else {
		dst = dst[:len(src)]
	}
	copy(dst, src)
	return dst
}

func sampleQuantileLinear(sorted []SampleValue, q float64) SampleValue {
	last := len(sorted) - 1
	if q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[last]
	}
	pos := q * float64(last)
	low := int(math.Floor(pos))
	high := int(math.Ceil(pos))
	if low == high {
		return sorted[low]
	}
	w := pos - float64(low)
	return sorted[low]*(1-w) + sorted[high]*w
}

func summarySketchSeed(key string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	seed := h.Sum64()
	if seed == 0 {
		return 1
	}
	return seed
}
