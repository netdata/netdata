# PromQL engine instructions

This directory is part of the Netdata repository. Follow the root [AGENTS.md](../../../AGENTS.md) and its
shared SOW lifecycle; use the active Netdata SOW for engine/integration changes. Retained standalone SOW
workspace state is private and does not define another source authority.

## Scope

This crate owns the Rust frontend, evaluator, ABI4 C header and generic source-bound
conformance suite. Netdata supplies contexts metadata, paged retained samples, temporary backing and API/output
consumers. Keep that library boundary intact when changing its physical repository layout.

Before changing frontend/evaluator/C ABI/accounting behavior or claiming compatibility, read
[the conformance workflow](../../../.agents/skills/tests-promql-conformance/SKILL.md), the affected contracts and
qualification cohorts. Use the Netdata root's review and approval rules; source moves do not requalify historical binaries.

## Runtime contracts

- Preserve the pinned same-input expression contract. Retained-data approximation belongs to the provider.
- Keep raw samples paged across both metrics and time. Frozen exact quantiles retain provider-owned temporary backing; the streaming evaluator uses accounted active-window RAM only for the approved raw-bit quantile/MAD cases.
- Contain ordinary Rust panics at the C boundary. Every build uses panic=unwind, including release-min, whose workspace profile aborts: set `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- Account resource ownership, work, time and concurrency. Implicit caps remain disabled; explicit controls remain active.
- Preserve the pinned AMD64/FMA-on arithmetic, byte/label/regex behavior and supported-target C interface.
- The crate is a member of the workspace in `src/crates`, which owns its edition, MSRV, profiles and dependency lock. Build output goes to `../target`.
- Historical receipts retain their actual source/binary identities. IMPORT.json records the earlier extraction.

## Commands

Run these from this directory:

- Build: cargo build --locked.
- Fixture units: cargo test --locked --features fixtures.
- Build profile: use the default dev profile. You MUST NOT run a `--release` or `--profile release-min` build or
  test unless the user asks for one.
  - `tests/promql-conformance/c_embedding.py` builds only release profiles; the same rule applies to it.
  - When the user asks: add `--release`, or `--profile release-min` with `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind`.
- Conformance: python3 -m pytest tests/promql-conformance. It builds the helper programs and the Prometheus oracle
  itself (dev profile), skips a check whose input is missing and says why; `--promql-require all` turns a missing
  input into a failure. The table of test groups is `tests/promql-conformance/test_conformance.py`.
- Conformance scripts run by hand: pass each helper program with `--binary` (dev build:
  `../target/debug/promql-*-fixture`, from `cargo build --locked --features fixtures,qualification --bins`). No
  script builds or guesses one.
- C/C++ embedding: python tests/promql-conformance/c_embedding.py --help.
- Differential qualification: follow tests/promql-conformance/README.md and its pinned original-source inputs.

Use installed toolchains. Do not install another toolchain implicitly or change production services for validation.
