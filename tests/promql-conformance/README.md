# PromQL conformance

The generic frontend, evaluator, source-bound fixtures and C/C++ qualification belong to the
[contained Rust library](../../src/crates/promql-engine/README.md). Its complete source and conformance suite
are ordinary files in this Netdata branch. The engine is a member of the Cargo workspace in `src/crates`.

See its [conformance guide](../../src/crates/promql-engine/tests/promql-conformance/README.md),
[approved engine decisions](../../src/crates/promql-engine/tests/promql-conformance/DESIGN.md)
and [import record](../../src/crates/promql-engine/IMPORT.json). The relocation qualification record has been
retired; read it with
`git show 62d24e4e1c:src/crates/promql-engine/tests/promql-conformance/extraction-qualification.json`.

Historical private captures under this directory's ignored `.tmp/` remain in place with their original
source and binary identities. The original experiment remains in `tests/promql-prototype/`. These
captures do not qualify a different source revision or live dbengine integration.

Run the generic checks from the library's directory:

```sh
cd src/crates/promql-engine
python3 -m pytest tests/promql-conformance
```

Run the commands of the library's conformance guide from `src/crates/promql-engine`. The harness keeps its
scratch data in `src/crates/target/promql-conformance`. Existing private Netdata evidence remains separately
retained and is not included in published source.
