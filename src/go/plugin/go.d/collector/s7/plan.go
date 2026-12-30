// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"cmp"
	"slices"
)

const (
	// maxBlock is the data a controller returns in one answer when it accepts the smallest PDU in use, 240 bytes, of
	// which 18 are headers. The library splits a longer read into several requests without a pause between them.
	maxBlock = 222
	// maxGap is the unused data worth reading to save a request, which costs the controller more than a few bytes.
	// Both ends of the gap are in the same area, so the bytes between them exist.
	maxGap = 32
)

// block is one read request and the tags it serves.
type block struct {
	area  area
	db    int
	start int
	size  int
	tags  []blockTag
}

type blockTag struct {
	index    int // in the configuration
	address  address
	typeName string
}

func (t blockTag) end() int { return t.address.start + typeSize[t.typeName] }

// planBlocks groups validated tags into as few requests as possible.
func planBlocks(configs []TagConfig) ([]block, error) {
	tags := make([]blockTag, 0, len(configs))
	for i, cfg := range configs {
		addr, name, err := cfg.parse()
		if err != nil {
			return nil, err
		}
		tags = append(tags, blockTag{
			index:    i,
			address:  addr,
			typeName: name,
		})
	}
	slices.SortStableFunc(tags, func(a, b blockTag) int {
		return cmp.Or(
			cmp.Compare(a.address.area, b.address.area),
			cmp.Compare(a.address.db, b.address.db),
			cmp.Compare(a.address.start, b.address.start),
		)
	})

	var blocks []block
	for _, tag := range tags {
		if len(blocks) > 0 {
			last := &blocks[len(blocks)-1]
			same := last.area == tag.address.area && last.db == tag.address.db
			if same && tag.address.start <= last.start+last.size+maxGap && tag.end()-last.start <= maxBlock {
				last.size = max(last.size, tag.end()-last.start)
				last.tags = append(last.tags, tag)
				continue
			}
		}
		blocks = append(blocks, newBlock(tag))
	}
	return blocks, nil
}

func newBlock(tags ...blockTag) block {
	b := block{
		area:  tags[0].address.area,
		db:    tags[0].address.db,
		start: tags[0].address.start,
		tags:  tags,
	}
	for _, tag := range tags {
		b.size = max(b.size, tag.end()-b.start)
	}
	return b
}

// split returns the block as two smaller ones, to isolate an address the controller does not have.
func (b block) split() []block {
	half := len(b.tags) / 2
	return []block{newBlock(b.tags[:half:half]...), newBlock(b.tags[half:]...)}
}
