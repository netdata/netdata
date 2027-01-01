// SPDX-License-Identifier: GPL-3.0-or-later

package modbus

import (
	"cmp"
	"slices"
)

// Limits of one read request, from the Modbus Application Protocol 1.1b3, sections 6.1 to 6.4.
const (
	maxRegistersPerRead = 125
	maxBitsPerRead      = 2000
)

// block is one read request and the tags it serves.
type block struct {
	table string
	start int
	count int
	tags  []blockTag
}

type blockTag struct {
	index  int // in the configuration
	offset int // registers or bits from the start of the block
	config TagConfig
}

// planBlocks groups the tags into as few requests as possible. It joins only addresses that touch or overlap: a
// device answers a request that covers one address it does not have with an error for the whole request.
func planBlocks(tags []TagConfig) []block {
	order := make([]int, len(tags))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(tags[a].table(), tags[b].table()), cmp.Compare(tags[a].Address, tags[b].Address))
	})

	var blocks []block
	for _, index := range order {
		tag := tags[index]
		size, limit := tag.size(), maxBitsPerRead
		if !tag.isBitTable() {
			limit = maxRegistersPerRead
		}
		if len(blocks) > 0 {
			last := &blocks[len(blocks)-1]
			touches := last.table == tag.table() && tag.Address <= last.start+last.count
			if touches && max(last.count, tag.Address+size-last.start) <= limit {
				last.add(index, tag)
				continue
			}
		}
		blk := block{
			table: tag.table(),
			start: tag.Address,
		}
		blk.add(index, tag)
		blocks = append(blocks, blk)
	}
	return blocks
}

func (b *block) add(index int, tag TagConfig) {
	b.tags = append(b.tags, blockTag{
		index:  index,
		offset: tag.Address - b.start,
		config: tag,
	})
	b.count = max(b.count, tag.Address+tag.size()-b.start)
}

// split returns the block as two smaller ones. Splitting a refused request isolates an address the device does not
// have, and finds the request size of a device that accepts less than the protocol allows.
func (b block) split() []block {
	half := len(b.tags) / 2
	var out []block
	for _, tags := range [][]blockTag{b.tags[:half], b.tags[half:]} {
		blk := block{
			table: b.table,
			start: tags[0].config.Address,
		}
		for _, tag := range tags {
			blk.add(tag.index, tag.config)
		}
		out = append(out, blk)
	}
	return out
}
