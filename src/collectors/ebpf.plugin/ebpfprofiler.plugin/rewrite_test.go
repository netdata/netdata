// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/ebpf-profiler/libpf"
)

// testSample is a wire sample in a readable form. Attributes are "key=value".
type testSample struct {
	Stack  int32
	Link   int32
	Attrs  []string
	Times  []uint64
	Values []int64
}

// testBatch builds profiles from readable samples and reads them back.
type testBatch struct {
	profiles pprofile.Profiles
	strs     map[string]int32
	attrs    map[string]int32
}

func newTestBatch() *testBatch {
	b := &testBatch{profiles: pprofile.NewProfiles(), strs: map[string]int32{}, attrs: map[string]int32{}}
	b.str("")
	dict := b.profiles.Dictionary()
	dict.AttributeTable().AppendEmpty()
	dict.MappingTable().AppendEmpty()
	dict.FunctionTable().AppendEmpty()
	dict.LocationTable().AppendEmpty()
	dict.StackTable().AppendEmpty()
	dict.LinkTable().AppendEmpty()
	return b
}

func (b *testBatch) str(s string) int32 {
	if index, ok := b.strs[s]; ok {
		return index
	}
	strs := b.profiles.Dictionary().StringTable()
	strs.Append(s)
	b.strs[s] = int32(strs.Len() - 1)
	return b.strs[s]
}

// attr returns the index of a string attribute, like the engine's table:
// one entry per distinct key and value.
func (b *testBatch) attr(key, value string) int32 {
	id := key + "=" + value
	if index, ok := b.attrs[id]; ok {
		return index
	}
	table := b.profiles.Dictionary().AttributeTable()
	attr := table.AppendEmpty()
	attr.SetKeyStrindex(b.str(key))
	attr.Value().SetStr(value)
	b.attrs[id] = int32(table.Len() - 1)
	return b.attrs[id]
}

// resource adds a resource with one profile of the given samples.
func (b *testBatch) resource(samples ...testSample) pprofile.ResourceProfiles {
	resource := b.profiles.ResourceProfiles().AppendEmpty()
	b.profile(resource, samples...)
	return resource
}

func (b *testBatch) profile(resource pprofile.ResourceProfiles, samples ...testSample) {
	if resource.ScopeProfiles().Len() == 0 {
		resource.ScopeProfiles().AppendEmpty()
	}
	profile := resource.ScopeProfiles().At(0).Profiles().AppendEmpty()
	for _, s := range samples {
		sample := profile.Samples().AppendEmpty()
		sample.SetStackIndex(s.Stack)
		sample.SetLinkIndex(s.Link)
		for _, attr := range s.Attrs {
			key, value, _ := cut(attr)
			sample.AttributeIndices().Append(b.attr(key, value))
		}
		sample.TimestampsUnixNano().FromRaw(s.Times)
		sample.Values().FromRaw(s.Values)
	}
}

func cut(attr string) (key, value string, ok bool) {
	for i := 0; i < len(attr); i++ {
		if attr[i] == '=' {
			return attr[:i], attr[i+1:], true
		}
	}
	return attr, "", false
}

// samples reads the samples of one profile back.
func (b *testBatch) samples(resource, profile int) []testSample {
	dict := b.profiles.Dictionary()
	samples := b.profiles.ResourceProfiles().At(resource).ScopeProfiles().At(0).Profiles().At(profile).Samples()
	out := []testSample{}
	for i := 0; i < samples.Len(); i++ {
		sample := samples.At(i)
		s := testSample{Stack: sample.StackIndex(), Link: sample.LinkIndex()}
		for _, index := range sample.AttributeIndices().AsRaw() {
			attr := dict.AttributeTable().At(int(index))
			s.Attrs = append(s.Attrs, dict.StringTable().At(int(attr.KeyStrindex()))+"="+attr.Value().Str())
		}
		if sample.TimestampsUnixNano().Len() > 0 {
			s.Times = sample.TimestampsUnixNano().AsRaw()
		}
		if sample.Values().Len() > 0 {
			s.Values = sample.Values().AsRaw()
		}
		out = append(out, s)
	}
	return out
}

// rowValue is the value the receiver stores for a sample: the sum of its
// values, or the number of its timestamps when it has no values.
func rowValue(s testSample) int64 {
	if len(s.Values) == 0 {
		return int64(len(s.Times))
	}
	var sum int64
	for _, v := range s.Values {
		sum += v
	}
	return sum
}

// profileTotals returns the total row value of every profile, in order.
func profileTotals(b *testBatch) []int64 {
	var totals []int64
	resources := b.profiles.ResourceProfiles()
	for r := 0; r < resources.Len(); r++ {
		for p := 0; p < resources.At(r).ScopeProfiles().At(0).Profiles().Len(); p++ {
			var total int64
			for _, s := range b.samples(r, p) {
				total += rowValue(s)
			}
			totals = append(totals, total)
		}
	}
	return totals
}

func TestRewriteMergesSamples(t *testing.T) {
	tests := map[string]struct {
		in   []testSample
		want []testSample
	}{
		"samples that differ only by thread ID and CPU merge": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=worker", "thread.id=11", "cpu.logical_number=0"}, Times: []uint64{100, 300}},
				{Stack: 1, Attrs: []string{"thread.name=worker", "thread.id=12", "cpu.logical_number=1"}, Times: []uint64{200}},
				{Stack: 1, Attrs: []string{"thread.name=worker", "thread.id=11", "cpu.logical_number=1"}, Times: []uint64{400}},
			},
			want: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=worker"}, Times: []uint64{100, 300, 200, 400}},
			},
		},
		"the earliest timestamp comes first, with its value": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"thread.id=11"}, Times: []uint64{500, 600}, Values: []int64{5, 6}},
				{Stack: 1, Attrs: []string{"thread.id=12"}, Times: []uint64{100, 700}, Values: []int64{1, 7}},
			},
			want: []testSample{
				{Stack: 1, Times: []uint64{100, 600, 500, 700}, Values: []int64{1, 6, 5, 7}},
			},
		},
		"different stacks stay apart": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"thread.id=11"}, Times: []uint64{100}},
				{Stack: 2, Attrs: []string{"thread.id=11"}, Times: []uint64{200}},
				{Stack: 1, Attrs: []string{"thread.id=12"}, Times: []uint64{300}},
			},
			want: []testSample{
				{Stack: 1, Times: []uint64{100, 300}},
				{Stack: 2, Times: []uint64{200}},
			},
		},
		"different remaining attributes stay apart": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=reader", "thread.id=11"}, Times: []uint64{100}},
				{Stack: 1, Attrs: []string{"thread.name=writer", "thread.id=12"}, Times: []uint64{200}},
				{Stack: 1, Attrs: []string{"thread.id=13"}, Times: []uint64{300}},
			},
			want: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=reader"}, Times: []uint64{100}},
				{Stack: 1, Attrs: []string{"thread.name=writer"}, Times: []uint64{200}},
				{Stack: 1, Times: []uint64{300}},
			},
		},
		"different links stay apart": {
			in: []testSample{
				{Stack: 1, Link: 1, Times: []uint64{100}},
				{Stack: 1, Link: 2, Times: []uint64{200}},
				{Stack: 1, Link: 1, Times: []uint64{300}},
			},
			want: []testSample{
				{Stack: 1, Link: 1, Times: []uint64{100, 300}},
				{Stack: 1, Link: 2, Times: []uint64{200}},
			},
		},
		"the order of attributes does not matter": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"label.a=1", "label.b=2"}, Times: []uint64{100}},
				{Stack: 1, Attrs: []string{"label.b=2", "label.a=1"}, Times: []uint64{200}},
			},
			want: []testSample{
				{Stack: 1, Attrs: []string{"label.a=1", "label.b=2"}, Times: []uint64{100, 200}},
			},
		},
		"samples with many attributes merge too": {
			in: []testSample{
				{Stack: 1, Attrs: []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=7"}, Times: []uint64{100}},
				{Stack: 1, Attrs: []string{"g=7", "f=6", "e=5", "d=4", "c=3", "b=2", "a=1"}, Times: []uint64{200}},
				{Stack: 1, Attrs: []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=8"}, Times: []uint64{300}},
			},
			want: []testSample{
				{Stack: 1, Attrs: []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=7"}, Times: []uint64{100, 200}},
				{Stack: 1, Attrs: []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=8"}, Times: []uint64{300}},
			},
		},
		"a sample with values does not merge with one without": {
			in: []testSample{
				{Stack: 1, Times: []uint64{100, 200}},
				{Stack: 1, Times: []uint64{300}, Values: []int64{50}},
				{Stack: 1, Times: []uint64{400}, Values: []int64{70}},
			},
			want: []testSample{
				{Stack: 1, Times: []uint64{100, 200}},
				{Stack: 1, Times: []uint64{300, 400}, Values: []int64{50, 70}},
			},
		},
		"nothing to merge": {
			in:   []testSample{{Stack: 1, Attrs: []string{"thread.name=worker"}, Times: []uint64{100}}},
			want: []testSample{{Stack: 1, Attrs: []string{"thread.name=worker"}, Times: []uint64{100}}},
		},
		"no samples": {in: nil, want: []testSample{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			batch := newTestBatch()
			batch.resource(tc.in...)
			before := profileTotals(batch)

			newRewriter(newSymbolizer(1 << 20)).rewrite(batch.profiles)

			assert.Equal(t, tc.want, batch.samples(0, 0))
			assert.Equal(t, before, profileTotals(batch))
		})
	}
}

// TestRewriteKeepsProfileTotals merges within each profile only: every
// profile keeps its total value, and equal samples of different profiles or
// resources stay apart.
func TestRewriteKeepsProfileTotals(t *testing.T) {
	batch := newTestBatch()
	var onCPU, offCPU []testSample
	for i := 0; i < 200; i++ {
		attrs := []string{
			fmt.Sprintf("thread.name=worker%d", i%3),
			fmt.Sprintf("thread.id=%d", 1000+i%17),
			fmt.Sprintf("cpu.logical_number=%d", i%8),
		}
		ts := uint64(1_000_000 - i*10)
		onCPU = append(onCPU, testSample{Stack: int32(1 + i%5), Attrs: attrs, Times: []uint64{ts, ts + 1}})
		offCPU = append(offCPU, testSample{Stack: int32(1 + i%7), Attrs: attrs, Times: []uint64{ts}, Values: []int64{int64(i) * 3}})
	}
	first := batch.resource(onCPU...)
	batch.profile(first, offCPU...)
	batch.resource(onCPU[:50]...)
	before := profileTotals(batch)
	rw := newRewriter(newSymbolizer(1 << 20))

	rw.rewrite(batch.profiles)

	assert.Equal(t, before, profileTotals(batch))
	assert.Equal(t, []int64{400, 59700, 100}, before)
	// 5 stacks x 3 thread names, 7 stacks x 3 thread names, and the same for the 50.
	sizes := []int{len(batch.samples(0, 0)), len(batch.samples(0, 1)), len(batch.samples(1, 0))}
	assert.Equal(t, []int{15, 21, 15}, sizes)
	for _, s := range batch.samples(0, 1) {
		require.NotEmpty(t, s.Times)
		for _, ts := range s.Times {
			assert.GreaterOrEqual(t, ts, s.Times[0], "the first timestamp is the earliest")
		}
	}

	// A second batch through the same rewriter is independent of the first.
	again := newTestBatch()
	again.resource(onCPU...)
	rw.rewrite(again.profiles)
	assert.Equal(t, []int64{400}, profileTotals(again))
	assert.Len(t, again.samples(0, 0), 15)
}

func TestRewriteLabelsTheResourceOfACgroup(t *testing.T) {
	const (
		service   = "/system.slice/example.service"
		container = "/system.slice/docker-0a1b.scope"
		pod       = "/kubepods.slice/kubepods-pod0a1b.slice/cri-containerd-0c1d.scope"
		unnamed   = "/user.slice/user-1000.slice/session-3.scope"
	)
	names := map[string]workload{
		service:   {unit: "example.service"},
		container: {container: "example"},
		pod: {
			container: "web", namespace: "shop", pod: "web-7d4b9c-x2x4z", k8sContainer: "web",
			ownerAttr: "k8s.replicaset.name", owner: "web-7d4b9c",
		},
	}
	tests := map[string]struct {
		samples      []testSample
		resource     map[string]any // attributes the resource has before
		wantResource map[string]any
		wantSamples  []testSample
	}{
		"service": {
			samples: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=a", "netdata.cgroup=" + service, "thread.id=1"}, Times: []uint64{100}},
				{Stack: 2, Attrs: []string{"netdata.cgroup=" + service, "thread.name=a"}, Times: []uint64{200}},
			},
			wantResource: map[string]any{"systemd.unit": "example.service"},
			wantSamples: []testSample{
				{Stack: 1, Attrs: []string{"thread.name=a"}, Times: []uint64{100}},
				{Stack: 2, Attrs: []string{"thread.name=a"}, Times: []uint64{200}},
			},
		},
		"container": {
			samples:      []testSample{{Stack: 1, Attrs: []string{"netdata.cgroup=" + container}, Times: []uint64{100}}},
			resource:     map[string]any{"container.id": "0a1b"},
			wantResource: map[string]any{"container.id": "0a1b", "container.name": "example"},
			wantSamples:  []testSample{{Stack: 1, Times: []uint64{100}}},
		},
		"pod": {
			samples:  []testSample{{Stack: 1, Attrs: []string{"netdata.cgroup=" + pod}, Times: []uint64{100}}},
			resource: map[string]any{"container.id": "0c1d"},
			wantResource: map[string]any{
				"container.id":        "0c1d",
				"container.name":      "web",
				"k8s.namespace.name":  "shop",
				"k8s.pod.name":        "web-7d4b9c-x2x4z",
				"k8s.container.name":  "web",
				"k8s.replicaset.name": "web-7d4b9c",
			},
			wantSamples: []testSample{{Stack: 1, Times: []uint64{100}}},
		},
		"the resource's own value wins": {
			samples:      []testSample{{Stack: 1, Attrs: []string{"netdata.cgroup=" + container}, Times: []uint64{100}}},
			resource:     map[string]any{"container.name": "published"},
			wantResource: map[string]any{"container.name": "published"},
			wantSamples:  []testSample{{Stack: 1, Times: []uint64{100}}},
		},
		"a cgroup without labels": {
			samples:      []testSample{{Stack: 1, Attrs: []string{"netdata.cgroup=" + unnamed}, Times: []uint64{100}}},
			wantResource: map[string]any{},
			wantSamples:  []testSample{{Stack: 1, Times: []uint64{100}}},
		},
		"samples disagree: no labels, and the samples become equal": {
			samples: []testSample{
				{Stack: 1, Attrs: []string{"netdata.cgroup=" + service}, Times: []uint64{100}},
				{Stack: 1, Attrs: []string{"netdata.cgroup=" + container}, Times: []uint64{200}},
			},
			wantResource: map[string]any{},
			wantSamples:  []testSample{{Stack: 1, Times: []uint64{100, 200}}},
		},
		"a sample without the cgroup": {
			samples: []testSample{
				{Stack: 1, Attrs: []string{"netdata.cgroup=" + service}, Times: []uint64{100}},
				{Stack: 2, Times: []uint64{200}},
			},
			wantResource: map[string]any{"systemd.unit": "example.service"},
			wantSamples: []testSample{
				{Stack: 1, Times: []uint64{100}},
				{Stack: 2, Times: []uint64{200}},
			},
		},
		"no cgroup": {
			samples:      []testSample{{Stack: 1, Attrs: []string{"thread.name=a"}, Times: []uint64{100}}},
			wantResource: map[string]any{},
			wantSamples:  []testSample{{Stack: 1, Attrs: []string{"thread.name=a"}, Times: []uint64{100}}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			batch := newTestBatch()
			resource := batch.resource(tc.samples...)
			require.NoError(t, resource.Resource().Attributes().FromRaw(tc.resource))

			rw := newRewriter(newSymbolizer(1 << 20))
			rw.workload = func(cgroup string) workload { return names[cgroup] }
			rw.rewrite(batch.profiles)

			assert.Equal(t, tc.wantResource, resource.Resource().Attributes().AsRaw())
			assert.Equal(t, tc.wantSamples, batch.samples(0, 0))

			// The paths are not exported.
			dict := batch.profiles.Dictionary()
			for i := 0; i < dict.AttributeTable().Len(); i++ {
				attr := dict.AttributeTable().At(i)
				if dict.StringTable().At(int(attr.KeyStrindex())) == attrCgroup {
					assert.Empty(t, attr.Value().Str())
				}
			}
		})
	}
}

// frameBatch builds a batch with one mapping of file "f1" and three
// locations: one without a line at address 0x1010, the same address again,
// and one the engine already named "known".
func frameBatch() *testBatch {
	batch := newTestBatch()
	dict := batch.profiles.Dictionary()
	dict.MappingTable().AppendEmpty().AttributeIndices().Append(batch.attr(attrFileID, "f1"))
	dict.FunctionTable().AppendEmpty().SetNameStrindex(batch.str("known"))
	for _, addr := range []uint64{0x1010, 0x1010} {
		loc := dict.LocationTable().AppendEmpty()
		loc.SetMappingIndex(1)
		loc.SetAddress(addr)
	}
	known := dict.LocationTable().AppendEmpty()
	known.SetMappingIndex(1)
	known.SetAddress(0x2000)
	known.Lines().AppendEmpty().SetFunctionIndex(1)
	dict.StackTable().AppendEmpty().LocationIndices().Append(1, 2, 3)
	batch.resource(testSample{Stack: 1, Times: []uint64{100}})
	return batch
}

// frameNames lists, per location, the names of its lines' functions.
func frameNames(profiles pprofile.Profiles) [][]string {
	dict := profiles.Dictionary()
	var out [][]string
	for l := 0; l < dict.LocationTable().Len(); l++ {
		names := []string{}
		lines := dict.LocationTable().At(l).Lines()
		for i := 0; i < lines.Len(); i++ {
			fn := dict.FunctionTable().At(int(lines.At(i).FunctionIndex()))
			names = append(names, dict.StringTable().At(int(fn.NameStrindex())))
		}
		out = append(out, names)
	}
	return out
}

func TestRewriteNamesFrames(t *testing.T) {
	mangled := tableOf(testSymbol{"_ZN3foo3barEv", 0x1000, 0x100})

	tests := map[string]struct {
		tables        map[string]*symbolTable
		wantFrames    [][]string
		wantFunctions int // function table entries, with the empty one
	}{
		"known executable: the unnamed frames share one demangled function": {
			map[string]*symbolTable{"f1": mangled},
			[][]string{{}, {"foo::bar"}, {"foo::bar"}, {"known"}}, 3,
		},
		"unknown executable: the frames stay without a line": {
			map[string]*symbolTable{"other": mangled},
			[][]string{{}, {}, {}, {"known"}}, 2,
		},
		"executable that cannot be read: the frames stay without a line": {
			map[string]*symbolTable{"f1": nil},
			[][]string{{}, {}, {}, {"known"}}, 2,
		},
		"address outside every function: the frames stay without a line": {
			map[string]*symbolTable{"f1": tableOf(testSymbol{"far", 0x9000, 0x10})},
			[][]string{{}, {}, {}, {"known"}}, 2,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sym, _ := loadedSymbolizer(1<<20, tc.tables)
			rw := newRewriter(sym)

			// Twice: the second batch is named from the cache.
			for range 2 {
				batch := frameBatch()
				rw.rewrite(batch.profiles)
				assert.Equal(t, tc.wantFrames, frameNames(batch.profiles))
				assert.Equal(t, tc.wantFunctions, batch.profiles.Dictionary().FunctionTable().Len())
			}
		})
	}
}

func TestRewriteForgetsNamesOfDroppedTables(t *testing.T) {
	first := tableOf(testSymbol{"first", 0x1000, 0x100})
	second := tableOf(testSymbol{"second", 0x1000, 0x100})
	tables := map[string]*symbolTable{"f1": first}
	sym, _ := loadedSymbolizer(1<<20, tables)
	rw := newRewriter(sym)

	batch := frameBatch()
	rw.rewrite(batch.profiles)
	require.Equal(t, [][]string{{}, {"first"}, {"first"}, {"known"}}, frameNames(batch.profiles))

	// The table is dropped and the file now loads with other content.
	sym.mu.Lock()
	sym.drop(sym.files["f1"])
	sym.mu.Unlock()
	tables["f1"] = second

	batch = frameBatch()
	rw.rewrite(batch.profiles)
	assert.Equal(t, [][]string{{}, {"second"}, {"second"}, {"known"}}, frameNames(batch.profiles))
	assert.Len(t, rw.names, 1)
}

// TestRewriteNamesFramesFromTheFile uses a table whose names stay in the
// executable: they are read when a frame needs them.
func TestRewriteNamesFramesFromTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "program")
	require.NoError(t, os.WriteFile(path, elfFile(t, elf.SHT_SYMTAB, elf.ELFCLASS64, []elfSym{
		{"_ZN3foo3barEv", elf.STT_FUNC, 1, 0x1000, 0x100},
	}), 0o600))
	file, err := os.Open(path)
	require.NoError(t, err)
	id, err := libpf.FileIDFromExecutableReader(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	sym := newSymbolizer(1 << 20)
	sym.files["f1"] = &symbolFile{id: id, source: fileSource{pid: -1, path: path}}
	rw := newRewriter(sym)
	named := [][]string{{}, {"foo::bar"}, {"foo::bar"}, {"known"}}
	unnamed := [][]string{{}, {}, {}, {"known"}}

	batch := frameBatch()
	rw.rewrite(batch.profiles)
	assert.Equal(t, named, frameNames(batch.profiles))
	require.True(t, sym.files["f1"].table.inFile())
	assert.Empty(t, rw.files, "the file is closed after the batch")

	// Without the file, a name already read is still known.
	require.NoError(t, os.Remove(path))
	batch = frameBatch()
	rw.rewrite(batch.profiles)
	assert.Equal(t, named, frameNames(batch.profiles))

	// A name not read before cannot be read any more: the frame stays
	// unnamed and the table is dropped.
	clear(rw.names)
	batch = frameBatch()
	rw.rewrite(batch.profiles)
	assert.Equal(t, unnamed, frameNames(batch.profiles))
	assert.Equal(t, symbolsNotLoaded, sym.files["f1"].state)
	assert.Equal(t, 0, sym.used)
}
