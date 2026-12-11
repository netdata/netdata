# Repository Rules

## Collector Consistency

When working on collectors, runtime behavior, metrics, charts, configuration, alerts, and authoritative documentation
sources MUST stay consistent in the source PR. Generated integration and umbrella documentation is
validated locally, then committed by the post-merge generated-artifact PR. Checklist and CI notes:
`.agents/skills/integrations-lifecycle/consistency.md`.

## Validation Commands

There is no full-project command matrix. Use the narrowest existing command that validates the changed subsystem,
and do not claim full-project validation from it. Local helper scripts such as `install.sh` may exist in a working
copy; inspect before use and do not assume they are tracked project interfaces.

## Go Test Style

- Prefer table-driven tests using `map[string]struct{}` keyed by case name when cases share setup and assertion
  shape. Map keys beat a `name` field in `[]struct{}`: names stay prominent and order-independent.
- Use separate test functions only when setup or assertions differ materially.
- Tests SHOULD compare a complete expected struct or map with the actual result instead of asserting individual
  fields, so missing and unexpected values are checked.
- Keep separate assertions for distinct behavior, such as errors, call counts, and input ownership.
- Focused comparisons MAY be used when unrelated or nondeterministic fields make whole-value comparison
  inappropriate.

## C Code

- Compilers and libcs: gcc, clang, glibc, musl.
- `libnetdata.h` includes everything in libnetdata (a couple of exceptions); do not include individual headers.
- `z`-suffixed allocators (`mallocz`, `reallocz`, `callocz`, `strdupz`, ...) call `fatal()` on failure, exiting the
  process. `freez()` accepts NULL.
- Reusable, generic, module-agnostic code goes to libnetdata.
- Doubly linked lists use the `DOUBLE_LINKED_LIST_*` macros.
- JSON: json-c for parsing, `buffer_json_*` for manual generation.

## Naming Conventions

- "Netdata Agent" (capitalized) for the product; "`netdata`" (lowercase, code-formatted) for the process.
- See `docs/DICTIONARY.md` for precise terminology.
