# Reusing a recent counter prefix

Counter queries can open successive cursors whose windows start inside the same
DBengine page. Previously, each cursor reconstructed the counter from the last
indexed page checkpoint. The provider now also retains one recent prefix: the
timestamp and exact counter value immediately before the first returned point of
a successful batch.

This is a fixed-size summary owned by the existing physical metric in the query.
It does not retain raw samples, another metadata catalogue, or another page.
The existing DBengine page cache and contexts references remain the owners of
data and metadata. Query-origin selection, units, resets, gaps, and legacy versus
anchored counter behavior remain unchanged.

## Correctness and lifetime

- Indexed checkpoint lookup still runs first, including its backing-file errors.
  A more recent eligible prefix can then replace that starting position.
- Backward seeks never use a prefix from their future.
- Publication happens only after a complete successful batch. Cancellation,
  end-of-stream, and a failure after partially decoding a batch preserve the
  previous recent prefix.
- Each cursor remembers whether it started from an interior recent prefix. That
  position must not become an indexed page checkpoint, even if another cursor
  changes the shared recent prefix before the first cursor reads.
- The prefix is copied when the existing checkpoint owner moves from inline to
  file-backed indexing. No pointer to the old owner survives a replacement.

On the measured AMD64 build, the added state is **16 bytes per counter checkpoint
owner and eight bytes per cursor**. These allocations use the existing query
accounting. This is not a universal 24-byte increase per query: a query may own
several metrics and cursors. Gauge cursors also gain the eight-byte field.

## Tests

The storage test (`test_storage` in [the integration checks](README.md#run-the-checks))
runs both codecs and requires all 18 moving-window rows in each read phase. The fixture is in
`prefix_cost_fixture()` in `src/web/api/promql/provider-test.c`. In one provider
query, fresh cursors return a moving two-point window over a native counter, a
legacy counter and a gauge, and every returned timestamp and value is checked.
The fixture uses no recent-prefix accessor, so it can also run with the earlier
provider. The separately expanded callback suite checks interleaved cursors,
backward seeks, signed legacy values, resets, reset gaps, mixed pages,
cancellation, indexed backing errors, and native/legacy failures partway through
a batch. Mid-batch cancellation was inspected through the publication path, not
executed with a dedicated hook.

No parser, Rust arithmetic, public ABI, storage format, streaming protocol, query
limit, or histogram policy changes are part of this optimization.
