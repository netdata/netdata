# Retiring a collector integration completely

Removing a collector means retiring its whole ownership surface, not only its implementation directory.

## 1. Establish the replacement and breaking contract

Before deletion, record whether the collector has a replacement and prove which contracts do not migrate automatically:

- module and stock-config identity;
- file and DynCfg job configuration;
- auto-discovery behavior;
- chart contexts, dimensions, alerts, dashboards, and queries;
- integration name and published Learn URL.

Collector and chart removal is a public-contract change. Obtain explicit approval for immediate removal or a staged
deprecation/migration plan before implementation.

## 2. Map the complete authoritative surface

Search the package path, module name, integration ID, stock-config path, emitted contexts, and discovery rule identity.
Include dynamically constructed references and all installation paths.

For a `go.d` collector, check at least:

- `src/go/plugin/go.d/collector/<module>/`;
- `src/go/plugin/go.d/collector/init.go`;
- `src/go/plugin/go.d/config/go.d.conf`;
- `src/go/plugin/go.d/config/go.d/<module>.conf`;
- `src/go/plugin/go.d/config/go.d/sd/`;
- `src/go/plugin/go.d/README.md`;
- `src/health/health.d/` and `src/health/guides/`;
- packaging/install/update scripts;
- replacement metadata, tests, and related-resource links;
- CI, CODEOWNERS, and repository-wide path/content references.

Classify every surviving product-name match. A separate collector, alert owner, log parser, OS group, exporter profile,
or product deployment guide is not a trace of the retired collector merely because it names the same product.

## 3. Preserve discovery without creating duplicate jobs

Read the discovery engine's rule evaluation semantics before changing a service rule. Some engines emit every matching
rule rather than stopping at the first match. If a generic exporter rule already covers the replacement, delete the
dedicated rule; changing its `module` can create two replacement jobs for one endpoint.

Validate the rendered stock configuration for a representative target and require exactly the intended replacement job.

## 4. Stop shipping; leave upgrades alone by default

Retiring a plugin removes it from every packaging path (install rules, RPM filelists, DEB scriptlet lists, static
build jobs, permission loops). By default it SHOULD NOT add upgrade cleanup: no installer function, package scriptlet,
or `%ghost` entry that deletes or preserves the retired plugin's files. The fping (`4322b1973d`) and HAProxy
(`0b15f38ac5`) retirements only removed list entries. Static-upgrade cleanup, as for `otel-signal-viewer`
(`723b3adc44`), is a user decision.

- Native packages remove the files the new package no longer owns; user copies in `/etc/netdata` stay.
- Static and source installs overlay the new files and keep the old plugin, which keeps running.
- The replacement's migration prerequisite MUST say what each install type leaves behind and which files the operator
  deletes.

## 5. Handle metadata and generated outputs by ownership

Delete the authoritative `metadata.yaml` (and any dormant sibling `taxonomy.yaml`) with the collector. Remove backlinks
and ownership assertions in replacement metadata and tests.

Generated outputs follow two cases:

1. A generated integration page and README symlink live inside the directory being retired. Delete them with the
   complete directory; retaining a generated-only directory is not a clean collector removal. The sensors retirement
   (`aba1472fe81a2c9367e6120e202846ce90adcaa9`) is the repository precedent.
2. Generated pages that survive elsewhere, umbrella pages, and gitignored catalogs are not hand-edited. Regenerate them
   locally for inspection and let the post-merge regeneration PR publish them (`../consistency.md`, "Delivery boundary",
   including the gitignored-catalog check).

## 6. Route deleted Learn pages

Integration pages are inserted into Learn by the integration pipeline. Deleting their source does not automatically
retarget historical redirects. Follow `.agents/skills/docs-learn-site-structure/recipes/delete-doc-page.md`:

1. identify every redirect anchored to the deleted GitHub source;
2. choose a live replacement or explicitly accept 404 behavior;
3. check whether source-PR CI ingests Learn after regenerating pages. If it does, land the cross-repository redirect
   surgery before the source deletion; otherwise land it no later than the deletion.
4. A replacement integration page published at the same route (same `learn_rel_path` and `sidebar_label`) keeps the
   tracked redirects to that route valid; ingest reports their catalogue entries as stale until they are repointed.
   When that page first appears through the post-merge `integrations-regen` PR, the route is empty on `master` until
   it merges: the learn `ingest.yml` ingests committed `master` without regenerating pages, so its legacy redirect gate
   fails (exit 3, nothing written) in between. Merge the regeneration PR right after the retirement.

## 7. Validate the clean end state

Run:

- focused tests for the registry, replacement collector/profile, and discovery engine;
- the collector package test sweep so registration/import drift fails;
- packaging script syntax and focused upgrade-path inspection;
- integration metadata and generated-doc validation (`integrations/README.md`);
- zero-reference searches for the retired package path, integration ID, stock-config path, contexts, and module wiring;
- a retain-list audit proving replacement and independent same-product integrations remain.

Inspect generated diffs, then restore or leave unstaged every generator-owned output that belongs to the post-merge
route.

## How I figured this out

Files read: `src/go/plugin/go.d/collector/init.go`, `src/go/plugin/go.d/config/go.d.conf`,
`src/go/plugin/go.d/config/go.d/sd/net_listeners.conf`,
`src/go/plugin/agent/discovery/sd/pipeline/{services.go,promport.go}`, `packaging/makeself/install-or-update.sh`,
`integrations/gen_integrations.py`, `integrations/gen_docs_integrations.py`, both integration CI workflows, the sensors
removal commit `aba1472fe81a2c9367e6120e202846ce90adcaa9`, and the Learn redirect ownership documented by the Learn
structure skill. For the post-merge window: netdata/learn @ b6dcda8a65c77f57fa1085256153ce3ef516b225
`.github/workflows/ingest.yml`, `ingest/autogenerateRedirects.py` (`gate_legacy_redirects`) and `ingest/ingest.py`
(`create_mdx_path_from_metadata`).

Commands run: `rg '<module>|<collector-path>|<integration-id>|<context-prefix>' src integrations packaging`; focused
registry, replacement, and discovery tests; integration metadata and generated-document validation; `git diff --check`.
