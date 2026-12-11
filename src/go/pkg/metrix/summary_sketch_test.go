// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var summarySketchTestTargets = []float64{0, 0.1, 0.5, 0.9, 0.99, 1}

// After the first quantiles call the sketch keeps its sorted reservoir current across observations.
// Every read must equal the quantiles of a fresh full sort of the reservoir.
func TestSummaryQuantileSketchQuantilesMatchFullSort(t *testing.T) {
	signedZeros := []SampleValue{0, math.Copysign(0, -1), 1, -1}

	tests := map[string]struct {
		capacity     int
		observations int
		readEvery    int
		value        func(r *rand.Rand, i int) SampleValue
	}{
		"reservoir filling, read every observation": {
			capacity:     64,
			observations: 64,
			readEvery:    1,
			value:        func(r *rand.Rand, _ int) SampleValue { return r.Float64() },
		},
		"reservoir replacement, read every observation": {
			capacity:     32,
			observations: 2000,
			readEvery:    1,
			value:        func(r *rand.Rand, _ int) SampleValue { return r.NormFloat64() * 1e6 },
		},
		"reservoir replacement, read every 7th observation": {
			capacity:     32,
			observations: 2000,
			readEvery:    7,
			value:        func(r *rand.Rand, _ int) SampleValue { return r.NormFloat64() },
		},
		"read once after the reservoir is full": {
			capacity:     16,
			observations: 300,
			readEvery:    300,
			value:        func(r *rand.Rand, _ int) SampleValue { return r.Float64() },
		},
		"duplicate values": {
			capacity:     16,
			observations: 1000,
			readEvery:    1,
			value:        func(r *rand.Rand, _ int) SampleValue { return SampleValue(r.IntN(4)) },
		},
		"signed zeros": {
			capacity:     8,
			observations: 500,
			readEvery:    1,
			value:        func(r *rand.Rand, _ int) SampleValue { return signedZeros[r.IntN(len(signedZeros))] },
		},
		"ascending values": {
			capacity:     16,
			observations: 300,
			readEvery:    1,
			value:        func(_ *rand.Rand, i int) SampleValue { return SampleValue(i) },
		},
		"descending values": {
			capacity:     16,
			observations: 300,
			readEvery:    1,
			value:        func(_ *rand.Rand, i int) SampleValue { return SampleValue(-i) },
		},
		"extreme finite values": {
			capacity:     8,
			observations: 500,
			readEvery:    1,
			value: func(r *rand.Rand, _ int) SampleValue {
				return []SampleValue{math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, 0}[r.IntN(4)]
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewPCG(1, 2))
			sketch := newSummaryQuantileSketch(tc.capacity, 42)
			for i := range tc.observations {
				sketch.observe(tc.value(r, i))
				if (i+1)%tc.readEvery == 0 {
					requireSketchMatchesFullSort(t, sketch, i+1)
				}
			}
		})
	}
}

// A clone starts without the sorted reservoir and evolves independently of its source.
func TestSummaryQuantileSketchCloneIsIndependent(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	source := newSummaryQuantileSketch(16, 7)
	for i := range 100 {
		source.observe(r.Float64())
		requireSketchMatchesFullSort(t, source, i+1)
	}

	clone := source.clone()
	assert.False(t, clone.sortedValid)
	assert.Nil(t, clone.sorted)

	for i := range 200 {
		source.observe(r.Float64())
		clone.observe(-r.Float64())
		requireSketchMatchesFullSort(t, source, 101+i)
		requireSketchMatchesFullSort(t, clone, 101+i)
	}
}

// A sketch that is never read keeps no sorted reservoir.
func TestSummaryQuantileSketchUnreadKeepsNoSortedReservoir(t *testing.T) {
	sketch := newSummaryQuantileSketch(8, 5)
	for i := range 100 {
		sketch.observe(SampleValue(i))
	}

	assert.False(t, sketch.sortedValid)
	assert.Nil(t, sketch.sorted)
}

func requireSketchMatchesFullSort(t *testing.T, sketch *summaryQuantileSketch, observations int) {
	t.Helper()

	fullSort := slices.Sorted(slices.Values(sketch.values))
	want := make([]SampleValue, len(summarySketchTestTargets))
	for i, q := range summarySketchTestTargets {
		want[i] = sampleQuantileLinear(fullSort, q)
	}

	// Equality is float ==, so the order of -0 and +0 among equal values is not compared:
	// it is unspecified for any unstable sort. The bit patterns below prove the values are exact.
	require.Equalf(t, want, sketch.quantiles(summarySketchTestTargets), "quantiles after %d observations", observations)
	require.Equalf(t, fullSort, sketch.sorted, "sorted reservoir after %d observations", observations)
	require.Equalf(t, sortedFloatBits(sketch.values), sortedFloatBits(sketch.sorted),
		"sorted reservoir bit patterns after %d observations", observations)
}

func sortedFloatBits(values []SampleValue) []uint64 {
	bits := make([]uint64, len(values))
	for i, v := range values {
		bits[i] = math.Float64bits(v)
	}
	slices.Sort(bits)
	return bits
}
