// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"fmt"
	"testing"

	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"
)

// Shape of the synthetic batch: a busy host, one reporting interval.
const (
	benchResources        = 200
	benchSamplesPerRes    = 40
	benchStacksPerRes     = 8
	benchFramesPerStack   = 24
	benchFiles            = 100
	benchLocationsPerFile = 40
)

// benchFileID is the file ID of the n-th synthetic executable.
func benchFileID(n int) string { return fmt.Sprintf("file%03d", n) }

// benchBatch builds a batch shaped like the engine's output: per sample the
// attributes thread.name, thread.id and cpu.logical_number, and on two
// resources of three the cgroup of the process; half of the locations have no line.
func benchBatch() pprofile.Profiles {
	profiles := pprofile.NewProfiles()
	dict := profiles.Dictionary()
	strs := dict.StringTable()
	strIndex := map[string]int32{}
	str := func(s string) int32 {
		if i, ok := strIndex[s]; ok {
			return i
		}
		strs.Append(s)
		strIndex[s] = int32(strs.Len() - 1)
		return strIndex[s]
	}
	attrIndex := map[string]int32{}
	attr := func(key, value string, number int64) int32 {
		id := fmt.Sprintf("%s=%s/%d", key, value, number)
		if i, ok := attrIndex[id]; ok {
			return i
		}
		a := dict.AttributeTable().AppendEmpty()
		a.SetKeyStrindex(str(key))
		if value != "" {
			a.Value().SetStr(value)
		} else {
			a.Value().SetInt(number)
		}
		attrIndex[id] = int32(dict.AttributeTable().Len() - 1)
		return attrIndex[id]
	}

	str("")
	dict.AttributeTable().AppendEmpty()
	dict.MappingTable().AppendEmpty()
	dict.FunctionTable().AppendEmpty()
	dict.LocationTable().AppendEmpty()
	dict.StackTable().AppendEmpty()
	dict.LinkTable().AppendEmpty()

	for f := 0; f < benchFiles; f++ {
		dict.MappingTable().AppendEmpty().AttributeIndices().Append(attr(attrFileID, benchFileID(f), 0))
		for l := 0; l < benchLocationsPerFile; l++ {
			loc := dict.LocationTable().AppendEmpty()
			loc.SetMappingIndex(int32(f + 1))
			loc.SetAddress(uint64(0x1000 + l*0x40 + 8))
			if l%2 == 1 {
				fn := dict.FunctionTable().AppendEmpty()
				fn.SetNameStrindex(str(fmt.Sprintf("interpreted_%d_%d", f, l)))
				loc.Lines().AppendEmpty().SetFunctionIndex(int32(dict.FunctionTable().Len() - 1))
			}
		}
	}
	locations := benchFiles * benchLocationsPerFile

	for r := 0; r < benchResources; r++ {
		resource := profiles.ResourceProfiles().AppendEmpty()
		resource.Resource().Attributes().PutInt("process.pid", int64(1000+r))
		resource.Resource().Attributes().PutStr("process.executable.name", fmt.Sprintf("program%d", r%50))
		firstStack := dict.StackTable().Len()
		for s := 0; s < benchStacksPerRes; s++ {
			stack := dict.StackTable().AppendEmpty()
			for fr := 0; fr < benchFramesPerStack; fr++ {
				stack.LocationIndices().Append(int32(1 + (r*131+s*17+fr*7)%locations))
			}
		}
		samples := resource.ScopeProfiles().AppendEmpty().Profiles().AppendEmpty().Samples()
		for i := 0; i < benchSamplesPerRes; i++ {
			sample := samples.AppendEmpty()
			sample.SetStackIndex(int32(firstStack + i%benchStacksPerRes))
			sample.AttributeIndices().Append(
				attr("thread.name", fmt.Sprintf("thread%d", (r+i)%3), 0),
				attr(attrThreadID, "", int64(r*100+i%10)),
				attr(attrCPUNumber, "", int64(i%16)),
			)
			if r%3 != 0 {
				sample.AttributeIndices().Append(attr(attrCgroup, fmt.Sprintf("/system.slice/unit%d.service", r%40), 0))
			}
			sample.TimestampsUnixNano().Append(uint64(1_000_000_000 + r*1000 + i))
		}
	}
	return profiles
}

// benchSymbolizer knows every executable of benchBatch, with mangled names.
func benchSymbolizer() *symbolizer {
	tables := map[string]*symbolTable{}
	for f := 0; f < benchFiles; f++ {
		var syms []testSymbol
		for l := 0; l < benchLocationsPerFile; l++ {
			name := fmt.Sprintf("_ZN4file%d8function%dEv", f%10, l%10)
			syms = append(syms, testSymbol{name, uint64(0x1000 + l*0x40), 0x40})
		}
		tables[benchFileID(f)] = tableOf(syms...)
	}
	sym, _ := loadedSymbolizer(64<<20, tables)
	return sym
}

// BenchmarkRewrite measures one batch through the rewriter in steady state:
// the symbol tables are loaded and the frame names are cached.
func BenchmarkRewrite(b *testing.B) {
	template := benchBatch()
	rw := newRewriter(benchSymbolizer())
	rw.workload = newCgroupNames(nil).labels
	warm := pprofile.NewProfiles()
	template.CopyTo(warm)
	rw.rewrite(warm)

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		batch := pprofile.NewProfiles()
		template.CopyTo(batch)
		b.StartTimer()
		rw.rewrite(batch)
	}
}

// benchCgroup is the cgroup of a container, the longest kind of path.
const benchCgroup = "/system.slice/docker-1f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a7988.scope"

// BenchmarkSampleHooks measures what the engine pays per sample for the
// workload labels: the key of the sample, and its attribute in the report.
func BenchmarkSampleHooks(b *testing.B) {
	labels := newWorkloadLabels(newCgroupNames(nil))
	meta := &samples.TraceEventMeta{ExtraMeta: map[libpf.String]string{metaCgroup: benchCgroup}}
	dict := pprofile.NewProfiles().Dictionary()
	manager := samples.NewAttrTableManager(map[string]int32{}, dict.AttributeTable())

	b.ReportAllocs()
	for b.Loop() {
		key := labels.CollectExtraSampleMeta(nil, meta)
		_ = labels.ExtraSampleAttrs(manager, key)
	}
}

// BenchmarkCgroupLabels measures the lookup of a cgroup that is in the
// cache, which the rewriter does once per resource of a batch.
func BenchmarkCgroupLabels(b *testing.B) {
	names := newCgroupNames(nil)
	for i := 0; i < 500; i++ {
		names.labels(fmt.Sprintf("/system.slice/unit%d.service", i))
	}
	names.labels(benchCgroup)

	b.ReportAllocs()
	for b.Loop() {
		_ = names.labels(benchCgroup)
	}
}
