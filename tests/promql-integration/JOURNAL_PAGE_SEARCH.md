# Journal page descriptor reuse

The demand reader and retention-expiry check search journal page descriptors by
end timestamp. Each search previously copied the selected descriptor once more
when its binary search finished. Both now retain the descriptor at the latest
right-bound update and use that copy. Every original search probe, cancellation
poll, selected-entry validation and file-reference operation remains.

The reader remembers the first verified page list even when the page cache
wins every lookup. A better disk candidate replaces that proof. A lookup
in a second journal cannot evict it when it finds no better candidate.
Read-ahead for the same metric and promise starts with the reader's proof and
changes only its own copy. A different file or offset requires a checksum even
when the list turns out to be outside the query.

Keeping the last probe would be incorrect: with endpoints 10, 20, 30 and 40,
searching for 25 probes indices 2 then 1, but must select index 2. The tests
check this case explicitly, including the actual copied-offset sequence.

There is no new heap allocation, retained cache or query-sized state. Each
search has one additional 20-byte source-level local descriptor; actual stack
layout depends on the compiler. Indexed journal bytes remain held by the
existing mapping reference. This assumes the existing immutable journal model;
external in-place modification between probes is not an equivalence claim.

## Tests

Run `python3 tests/promql-integration/journal_pages.py --cc gcc` (or `--cc clang`).
The runner extracts actual search/CRC code, journal layouts and mapped-access
handling. Its cases cover empty/singleton tables, first/middle/gap/last/past-end
selection, upper bounds, second-probe cancellation, selected versus discarded
invalid extent indices, alternating journals, a bad checksum in a third file,
and reference/frame cleanup. Surrounding types, locks,
references and control are explicit shims; extent geometry accepts only the
fixture's 4096-byte extent. `--expect-baseline` selects the previous duplicate-read
expectation when testing an unchanged baseline checkout.

The runner does not compile on the current tree: its extraction list does not copy
`journal_first_page()`, a helper that `src/database/engine/demand.c` now uses.

The real Agent fixture runs in the `journal-order` phase of `storage.py`. It persists
separate pages, evicts cached descriptors, and checks actual reader positions and
promise-expiry boundaries.
