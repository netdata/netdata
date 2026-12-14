// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"encoding/binary"
	"os"
	"strings"
	"sync"

	"github.com/ianlancetaylor/demangle"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pprofile"
)

const (
	// The engine puts thread.id and cpu.logical_number on every sample. They
	// are near-unique per sample and of little use as filters, and the
	// receiver indexes every attribute, so they are left out.
	attrThreadID  = "thread.id"
	attrCPUNumber = "cpu.logical_number"
	// attrFileID names an executable on a mapping; the symbolizer's key.
	attrFileID = "process.executable.build_id.htlhash"

	// functionNameCache bounds the remembered demangled function names.
	functionNameCache = 32768
	// maxSymbolName is the longest symbol name read from a file.
	maxSymbolName = 4096
	// mergeKeyAttrs is how many attributes of a sample the fixed-size merge
	// key holds; samples with more use a string key.
	mergeKeyAttrs = 5
)

// attribute classes of one batch, by index in its attribute table.
const (
	attrKeep uint8 = iota
	attrDrop
	attrCgroupPath
)

// rewriter prepares each batch for export:
//   - it names the native frames the engine left without a function;
//   - it removes the sample attributes that would only add index entries;
//   - it replaces the cgroup that the samples of a process carry with the
//     workload labels of the cgroup, on the resource of the process;
//   - it merges the samples that became equal, so the receiver stores one
//     row per distinct stack and attribute set of a process.
//
// The engine delivers one batch at a time; the buffers are reused.
type rewriter struct {
	sym *symbolizer
	mu  sync.Mutex

	// workload returns the labels of a cgroup; nil means no labels.
	workload func(cgroup string) workload

	class   []uint8  // per attribute: keep, drop or the cgroup of the process
	fileIDs []string // per attribute: the file ID it carries, if any

	tables   []*symbolTable // per mapping, once resolved
	resolved []bool
	named    map[string]int32 // function name -> function index, per batch
	names    map[functionKey]string
	evicted  uint64                    // the symbolizer's eviction count names was built under
	files    map[*symbolTable]*os.File // executables opened for names in this batch; nil: cannot be opened
	nameBuf  []byte

	merged     map[mergeKey]int32 // sample key -> index of the first such sample
	mergedWide map[string]int32
	wideKey    []byte
	remove     []bool
	removeNext int

	dropAttribute func(int32) bool
	dropSample    func(pprofile.Sample) bool
}

type functionKey struct {
	table *symbolTable
	index int32
}

// mergeKey identifies the samples of one profile that the receiver would
// store as equal rows: same stack, link and attributes. Samples with values
// (off-CPU time) never merge with samples without (one observation per
// timestamp), because the receiver computes their value differently.
type mergeKey struct {
	stack, link int32
	valued      bool
	count       uint8
	attrs       [mergeKeyAttrs]int32
}

func newRewriter(sym *symbolizer) *rewriter {
	rw := &rewriter{
		sym:        sym,
		named:      map[string]int32{},
		names:      map[functionKey]string{},
		files:      map[*symbolTable]*os.File{},
		nameBuf:    make([]byte, maxSymbolName),
		merged:     map[mergeKey]int32{},
		mergedWide: map[string]int32{},
	}
	rw.dropAttribute = func(index int32) bool {
		if index < 0 || int(index) >= len(rw.class) {
			return false
		}
		return rw.class[index] != attrKeep
	}
	rw.dropSample = func(pprofile.Sample) bool {
		remove := rw.remove[rw.removeNext]
		rw.removeNext++
		return remove
	}
	return rw
}

func (rw *rewriter) rewrite(profiles pprofile.Profiles) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	statBatches.Add(1)
	rw.sym.startBatch()

	dict := profiles.Dictionary()
	cgroups := rw.classifyAttributes(dict)
	rw.nameFrames(dict)
	rw.closeFiles()

	var in, out int
	resources := profiles.ResourceProfiles()
	for r := 0; r < resources.Len(); r++ {
		resource := resources.At(r)
		if cgroups {
			rw.labelResource(dict, resource)
		}
		scopes := resource.ScopeProfiles()
		for s := 0; s < scopes.Len(); s++ {
			profs := scopes.At(s).Profiles()
			for p := 0; p < profs.Len(); p++ {
				samples := profs.At(p).Samples()
				in += samples.Len()
				rw.mergeSamples(samples)
				out += samples.Len()
			}
		}
	}
	if cgroups {
		rw.clearCgroups(dict)
	}
	statSamplesIn.Add(int64(in))
	statSamplesOut.Add(int64(out))
}

// classifyAttributes fills class and fileIDs for the batch. It reports
// whether samples of the batch carry the cgroup of their process.
func (rw *rewriter) classifyAttributes(dict pprofile.ProfilesDictionary) (cgroups bool) {
	strs := dict.StringTable()
	attrs := dict.AttributeTable()
	rw.class = resize(rw.class, attrs.Len())
	rw.fileIDs = resize(rw.fileIDs, attrs.Len())
	for i := 0; i < attrs.Len(); i++ {
		attr := attrs.At(i)
		key := attr.KeyStrindex()
		if key < 0 || int(key) >= strs.Len() {
			continue
		}
		switch strs.At(int(key)) {
		case attrThreadID, attrCPUNumber:
			rw.class[i] = attrDrop
		case attrCgroup:
			rw.class[i] = attrCgroupPath
			cgroups = true
		case attrFileID:
			rw.fileIDs[i] = attr.Value().Str()
		}
	}
	return cgroups
}

// clearCgroups empties the cgroup attributes, which no sample refers to
// any more, so the paths are not exported with the batch.
func (rw *rewriter) clearCgroups(dict pprofile.ProfilesDictionary) {
	attrs := dict.AttributeTable()
	for i, class := range rw.class {
		if class == attrCgroupPath {
			attrs.At(i).Value().SetStr("")
		}
	}
}

// resize returns s with n zero elements, reusing its memory.
func resize[T any](s []T, n int) []T {
	if cap(s) < n {
		return make([]T, n)
	}
	s = s[:n]
	clear(s)
	return s
}

// nameFrames gives every location without a line the function its address
// belongs to, when the executable of the location has a symbol table. The
// engine already moved return addresses back into their call instruction.
func (rw *rewriter) nameFrames(dict pprofile.ProfilesDictionary) {
	if evicted := rw.sym.evicted.Load(); evicted != rw.evicted {
		// The cache keys point to tables that are gone.
		rw.evicted = evicted
		clear(rw.names)
	}
	mappings := dict.MappingTable()
	rw.tables = resize(rw.tables, mappings.Len())
	rw.resolved = resize(rw.resolved, mappings.Len())
	clear(rw.named)

	strs := dict.StringTable()
	functions := dict.FunctionTable()
	locations := dict.LocationTable()
	for l := 0; l < locations.Len(); l++ {
		loc := locations.At(l)
		mapping := int(loc.MappingIndex())
		if mapping <= 0 || mapping >= len(rw.tables) || loc.Lines().Len() > 0 {
			continue
		}
		if !rw.resolved[mapping] {
			rw.resolved[mapping] = true
			rw.tables[mapping] = rw.mappingTable(mappings.At(mapping))
		}
		table := rw.tables[mapping]
		if table == nil {
			continue
		}
		name := rw.frameName(table, loc.Address())
		if name == "" {
			continue
		}
		function, seen := rw.named[name]
		if !seen {
			strs.Append(name)
			fn := functions.AppendEmpty()
			fn.SetNameStrindex(int32(strs.Len() - 1))
			function = int32(functions.Len() - 1)
			rw.named[name] = function
		}
		loc.Lines().AppendEmpty().SetFunctionIndex(function)
	}
}

// mappingTable finds the symbol table of a mapping's executable.
func (rw *rewriter) mappingTable(mapping pprofile.Mapping) *symbolTable {
	indices := mapping.AttributeIndices()
	for i := 0; i < indices.Len(); i++ {
		index := int(indices.At(i))
		if index >= 0 && index < len(rw.fileIDs) && rw.fileIDs[index] != "" {
			return rw.sym.table(rw.fileIDs[index])
		}
	}
	return nil
}

// frameName returns the demangled name of the function at addr, or "".
// The demangled names are remembered per function: the same functions come
// back in every batch, at many addresses.
func (rw *rewriter) frameName(table *symbolTable, addr uint64) string {
	i, ok := table.find(addr)
	if !ok {
		return ""
	}
	key := functionKey{table, int32(i)}
	if name, ok := rw.names[key]; ok {
		return name
	}
	var file *os.File
	if table.inFile() {
		if file = rw.file(table); file == nil {
			return ""
		}
	}
	raw := table.name(i, file, rw.nameBuf)
	if raw == "" {
		return ""
	}
	// Filter returns the name unchanged when it is not a mangled one. The
	// clone keeps the cache from holding on to the table.
	name := strings.Clone(demangle.Filter(raw, demangle.NoParams))
	if len(rw.names) >= functionNameCache {
		clear(rw.names)
	}
	rw.names[key] = name
	return name
}

// file opens the executable of a table for this batch.
func (rw *rewriter) file(table *symbolTable) *os.File {
	file, tried := rw.files[table]
	if !tried {
		var err error
		if file, err = table.source.open(table.id); err != nil {
			file = nil
			rw.sym.forget(table)
		}
		rw.files[table] = file
	}
	return file
}

func (rw *rewriter) closeFiles() {
	for table, file := range rw.files {
		if file != nil {
			_ = file.Close()
		}
		delete(rw.files, table)
	}
}

// labelResource puts the workload labels of the resource's process on the
// resource. The samples say which cgroup the process is in; they agree
// unless the process ID was reused while the batch was collected, and then
// the resource gets no labels. mergeSamples removes the cgroup from the
// samples.
func (rw *rewriter) labelResource(dict pprofile.ProfilesDictionary, resource pprofile.ResourceProfiles) {
	if rw.workload == nil {
		return
	}
	cgroup := int32(-1)
	scopes := resource.ScopeProfiles()
	for s := 0; s < scopes.Len(); s++ {
		profs := scopes.At(s).Profiles()
		for p := 0; p < profs.Len(); p++ {
			samples := profs.At(p).Samples()
			for i := 0; i < samples.Len(); i++ {
				indices := samples.At(i).AttributeIndices()
				for a := 0; a < indices.Len(); a++ {
					index := indices.At(a)
					if index < 0 || int(index) >= len(rw.class) || rw.class[index] != attrCgroupPath {
						continue
					}
					if cgroup >= 0 && cgroup != index {
						return
					}
					cgroup = index
				}
			}
		}
	}
	if cgroup < 0 {
		return
	}
	value := dict.AttributeTable().At(int(cgroup)).Value()
	if value.Type() != pcommon.ValueTypeStr {
		return
	}
	attrs := resource.Resource().Attributes()
	rw.workload(value.Str()).each(func(key, value string) {
		// A value the process published itself wins.
		if _, exists := attrs.Get(key); !exists {
			attrs.PutStr(key, value)
		}
	})
}

// mergeSamples removes the dropped attributes from the samples of one
// profile and merges the samples that are then equal. The merged sample
// keeps every timestamp and value, so its row value is the sum of the rows
// it replaces, and its first timestamp is the earliest of them.
func (rw *rewriter) mergeSamples(samples pprofile.SampleSlice) {
	clear(rw.merged)
	clear(rw.mergedWide)
	rw.remove = resize(rw.remove, samples.Len())
	removed := false
	for i := 0; i < samples.Len(); i++ {
		sample := samples.At(i)
		indices := sample.AttributeIndices()
		indices.RemoveIf(rw.dropAttribute)

		var first int32
		var seen bool
		if n := indices.Len(); n <= mergeKeyAttrs {
			key := mergeKey{
				stack: sample.StackIndex(), link: sample.LinkIndex(),
				valued: sample.Values().Len() > 0, count: uint8(n),
			}
			for a := 0; a < n; a++ {
				// Insertion sort: the engine does not order custom labels.
				v := indices.At(a)
				at := a
				for ; at > 0 && key.attrs[at-1] > v; at-- {
					key.attrs[at] = key.attrs[at-1]
				}
				key.attrs[at] = v
			}
			if first, seen = rw.merged[key]; !seen {
				rw.merged[key] = int32(i)
			}
		} else {
			key := rw.wideMergeKey(sample)
			if first, seen = rw.mergedWide[string(key)]; !seen {
				rw.mergedWide[string(key)] = int32(i)
			}
		}
		if seen {
			mergeInto(samples.At(int(first)), sample)
			rw.remove[i] = true
			removed = true
		}
	}
	if removed {
		rw.removeNext = 0
		samples.RemoveIf(rw.dropSample)
	}
}

// wideMergeKey encodes the merge key of a sample with many attributes.
func (rw *rewriter) wideMergeKey(sample pprofile.Sample) []byte {
	indices := sample.AttributeIndices()
	n := indices.Len()
	key := rw.wideKey[:0]
	key = binary.LittleEndian.AppendUint32(key, uint32(sample.StackIndex()))
	key = binary.LittleEndian.AppendUint32(key, uint32(sample.LinkIndex()))
	if sample.Values().Len() > 0 {
		key = append(key, 1)
	} else {
		key = append(key, 0)
	}
	start := len(key)
	for a := 0; a < n; a++ {
		key = binary.LittleEndian.AppendUint32(key, uint32(indices.At(a)))
	}
	// Order the attributes: insertion sort over the 4-byte fields.
	body := key[start:]
	for a := 1; a < n; a++ {
		for at := a; at > 0; at-- {
			left, right := body[(at-1)*4:at*4], body[at*4:(at+1)*4]
			if binary.LittleEndian.Uint32(left) <= binary.LittleEndian.Uint32(right) {
				break
			}
			var tmp [4]byte
			copy(tmp[:], left)
			copy(left, right)
			copy(right, tmp[:])
		}
	}
	rw.wideKey = key
	return key
}

// mergeInto appends the observations of src to dst, keeping the earliest
// timestamp first: the receiver stamps a row with its first timestamp.
func mergeInto(dst, src pprofile.Sample) {
	dstTimes, dstValues := dst.TimestampsUnixNano(), dst.Values()
	srcTimes, srcValues := src.TimestampsUnixNano(), src.Values()
	timesAt, valuesAt := dstTimes.Len(), dstValues.Len()
	paired := timesAt == valuesAt && srcTimes.Len() == srcValues.Len()

	srcTimes.MoveAndAppendTo(dstTimes)
	srcValues.MoveAndAppendTo(dstValues)

	if timesAt > 0 && dstTimes.Len() > timesAt && dstTimes.At(timesAt) < dstTimes.At(0) {
		earliest := dstTimes.At(timesAt)
		dstTimes.SetAt(timesAt, dstTimes.At(0))
		dstTimes.SetAt(0, earliest)
		if paired {
			value := dstValues.At(valuesAt)
			dstValues.SetAt(valuesAt, dstValues.At(0))
			dstValues.SetAt(0, value)
		}
	}
}
