# Journal metric lookup

DBengine's demand reader finds a metric UUID in a sorted journal directory.
Previously, every binary-search probe separately established and closed the
mapped-file access context. The lookup now establishes that context once for
the search. It still copies and compares the same records in the same order.

The directory's complete byte range is checked before searching. Empty
directories return without accessing the mapping. An unreadable mapped page
still fails the lookup, closes its context and leaves the caller responsible
for the same descriptor error and reference cleanup. Both demand reads and
promise expiration use this lookup.

This change adds no query state or allocation. The existing mapping reference
spans the search. The additional diagnostic site uses the existing per-thread
log rate limiter. Page-list searches, their cancellation callbacks, CRC checks,
file selection and sample decoding remain unchanged.

## Isolated test

Run `CC=gcc python3 -m pytest tests/promql-integration -k test_journal_lookup`, or select Clang
with `CC=clang`. The test extracts the actual lookup functions and journal
structs, and compiles them with the actual mapped-access macros and signal
handler. Only surrounding types, logging and mapping construction are supplied
by the fixture. Each run keeps its sources, executable and receipt in a
`journal-lookup-*` directory of the run's scratch directory, until the run ends
(see [Scratch and evidence](README.md#scratch-and-evidence)).

The fixture checks empty, singleton and larger directories, all present UUIDs
and intervening absent keys, invalid geometry, an unreadable page after a
successful probe, enclosing-context cleanup, signal mask restoration and a
successful subsequent lookup.
