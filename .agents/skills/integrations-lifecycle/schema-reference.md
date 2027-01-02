# Schema reference

What each JSON Schema under `integrations/schemas/` validates, the entry shape it expects, and the behavior a reader
cannot see in the schema file itself. Field-by-field types, enums, and required lists are read from the schema file;
this document does not transcribe them. Collector field content is `.agents/skills/collectors-metadata-yaml/`;
validation mechanics (`make_validator`, the custom format, fatal warnings, non-strict schemas) are in `pipeline.md`.

## Shared definitions: `shared.json`

Referenced by most other schemas as `./shared.json#/$defs/<name>`, so an edit here changes every consumer at once.

- `page_description`: the explicit page meta description (50 to 160 characters, trimmed plain text, `format:
  netdata-balanced-parentheses`; the pattern rejects any leading hyphen). Used by `instance.description`,
  `secretstore.meta.description`, and `service_discovery.meta.description`. Contract: `description-authoring.md`.
- `id`: the deduplication key (`dedupe_integrations`).
- `instance`: name, link, categories, icon, optional `description` and `variables`. `name` drives the slug, the sidebar
  label, and the id; `categories` must name `categories.yaml` ids (fallback behavior: `pipeline.md`); `icon_filename` is
  a filename in the website repository's icon directory; `variables` triggers the second Jinja pass.
- `keywords`: emitted into the `<!--startmeta` block.
- `short_setup` and `full_setup`: the two setup shapes; `setup-generic.md` renders both. In `full_setup`, an option's
  `detailed_description` turns the table cell into a link to an `h5` section below the table, `group` adds a Group
  column, and for collectors only `render_collectors` defaults a per-example `folding` to the parent
  `examples.folding.enabled`. The option entry is closed: any other key (`details`, a per-option `section_name`) fails
  validation, because the template would drop it silently.
- `troubleshooting`: `errors.list[]` (`error`, `cause`, `fix` required; `when`, `source` optional; the entry is closed
  with `additionalProperties: false`) rendered as `### Known Errors`, and the legacy `problems.list[]` (both fields
  optional) rendered as `### Other Problems`. The template adds `### Diagnostics` for `go.d.plugin`, `python.d.plugin`,
  and `charts.d.plugin` collectors and `### Test Notification` for agent notifications. Entry content:
  `.agents/skills/collectors-metadata-yaml/troubleshooting.md`.
- `_folding` and `_folding_relaxed` (title optional).
- `agent_prompt` and `agent_prompt_vetted`: "Agent prompt keys" below.

## Agent prompt keys

Every integration gets a generated `agent_prompt` (`pipeline.md`, "Stage 1: agent prompts"). Two optional source keys,
both named `agent_prompt`, change it.

**The override** is a string on the entry (for collectors, on the module) or on a deploy method. On an entry it replaces
the generated prompt; on a deploy method it adds that method's own prompt.

- Write it as a YAML literal block scalar (`agent_prompt: |`). Start at `## Goal` and end before Rules.
- It MUST NOT have its own `## Rules` section: the generator appends the shared one, and fails on a second one.
- On a deploy entry or method, it MUST have the line `{% install_command %}` once, alone at column 0 inside a code
  fence. Generation fails without it.
- Write one by hand when the generated prompt would not be safe. The BMP entry of `netflow-plugin` and the NPM catalog's
  syslog entry are examples: each opens a listener without authentication. Such a prompt MUST make the agent ask for the
  address, refuse a wildcard address unless the user explicitly chooses it, and wait before it applies anything. Pin
  every sentence that restricts the agent in `integrations/tests/test_agent_prompts.py`.
- `agent_prompt: ''` on an entry means that the integration has no prompt. Use it only when no prompt would help, or when
  neither a generated nor a hand-written one would be safe, say why in a comment in the source, and add the id to
  `WITHOUT_PROMPT` in `integrations/tests/test_agent_prompts.py`. No other empty prompt passes the tests. An empty
  string on a deploy method is the same as no key.

**The marker** is `agent_prompt: true` on an item of `setup.prerequisites.list` or `setup.configuration.examples.list`,
in `full_setup` only. It lets the generated prompt carry that content. Without it, the prompt names a prerequisite by
its title only and has no example.

- Mark content only when an agent can apply it as written, safely, on any machine.
- Do not mark content that has a change to another product as a step to carry out: the Rules forbid the agent to do it.
- Mark at most one example of an entry. Generation fails on a second one.
- The marker has no effect on an entry with an override. An option's `default_value` never reaches the
  prompt, except the interval of a go.d collector that collects less often than every 30 seconds: the Verify section
  names its `update_every`, to say how long to wait.

Metadata that a producer generates needs the key in the producer. The ibm.d `docgen` emits neither key, so ibm.d modules
always get the generated prompt. The NPM catalog sets the override of its SNMP trap entries in
`integrations/gen_npm_catalog.py` (`SNMP_TRAPS_PROMPT`), and the one of its syslog entry (`SYSLOG_PROMPT`).

## Collector-shaped schemas

### `collector.json`

Top level: `plugin_name`, optional `profile_coverage`, and `modules[]`, one module per integration. The top-level
`plugin_name` is copied onto every `module.meta.plugin_name` by `load_collectors`, so the two agree by construction.
Required at the module root: `meta`, `overview`, `setup`, `troubleshooting`, `metrics`; on `meta`:
`plugin_name`, `module_name`, `monitored_instance`, `keywords`, `related_resources`,
`info_provided_to_referring_integrations`.

Behavior not visible in the schema:

- `related_resources.integrations.list[]`: a Draft-7 `dependencies` keyword makes `module_name` required whenever
  `monitored_instance_name` is set. It is the only `dependencies` use in the repository's schemas. Resolution is the
  cascading lookup in `pipeline.md`; an unresolvable reference is a fatal warning.
- `info_provided_to_referring_integrations.description` is rendered on OTHER pages that reference this module.
- `alerts[]` and `excluded_alerts[]` hold alert names only. Whether each `alerts` name is a stock alert that no
  declared context derives, and each `excluded_alerts` name one that a declared context derives, is checked by
  `integrations/tests/test_health_alerts.py`, not by the schema; the alert table itself is derived
  (`.agents/skills/collectors-metadata-yaml/alerts-and-meta.md#1-alerts-derived-from-the-health-configuration`).
- `metrics.dynamic_context_prefixes[]` feeds the catalogue's `contexts` export (`in-app-contract.md`) and the dormant
  taxonomy tooling; `metrics.dynamic_collect_plugins[]` only the taxonomy tooling (`consistency.md`, "The dormant
  collector taxonomy"). Nothing renders either.
- `profile_coverage.modules.<meta.id>[]` is allowed only in the Prometheus collector's metadata file, and
  `metrics.profile_coverage` is a generated in-memory projection that must never be authored
  (`how-tos/prometheus-profile-metadata.md`).
- `functions.list[].function_name` is the collector's overridden public Function name; when absent the page renders
  `<module>:<id>` (`.agents/skills/collectors-metadata-yaml/alerts-and-meta.md#5-functions-live-data`).
- `functions.list[].parameters[].default` is a string only. `returns.columns[].visibility` is rendered as a table cell
  by `templates/functions.md`; the `hidden` value does not suppress the column. Function display-name capitalization:
  `.agents/skills/collectors-metadata-yaml/alerts-and-meta.md#5-functions-live-data`.
- `additionalProperties: false` is set only on `profile_coverage`, the two `metrics.dynamic_*` list entries, and (via
  `shared.json`) `instance.variables`, the `full_setup` option entry and the troubleshooting `errors.list[]` entry, so
  unknown module keys pass through (`gotchas.md`, `alternative_monitored_instances`).

### `flows.json` and `device.json`

Tiny schemas that `$ref` `collector.json`: NetFlow, IPFIX, sFlow and flow-enrichment entries (`integration_type: flows`)
and the generated NPM catalog entries (`integration_type: device`) validate as collectors. Fork the schema only when
type-specific fields diverge.

## Thin schemas

Each is a single entry or an array of entries (`oneOf`); `id`, `meta`, and `keywords` are required everywhere; `meta` is
`shared.instance` except for `secretstore.json` and `service_discovery.json`, which define their own `$defs.meta`
(`kind`, `name`, `link`, `icon_filename`, `description`, plus `tagline` for discoverers; no `categories`, no
`variables`), so a `shared.json` edit does not reach those two. `setup` is `oneOf [short_setup, full_setup]` unless
stated.

- `exporter.json`: `overview.exporter_description` (required) and `exporter_limitations` (required, may be empty,
  rendered as `## Limitations` when non-empty); `setup` is `full_setup`; `troubleshooting` optional.
- `agent_notification.json`: `overview.notification_description` and `notification_limitations` (same pattern); optional
  `global_setup` whose two booleans (`severity_filtering`, `http_proxy`) are required only when the object is present;
  `troubleshooting` optional.
- `cloud_notification.json`: no `overview`; `setup` required; `troubleshooting` optional; the same optional
  `global_setup` as agent notifications. `integrations/cloud-notifications/metadata.yaml` is one file holding the whole
  array.
- `authentication.json`: `overview.authentication_description` and `authentication_limitations`; `troubleshooting`
  optional. `integrations/cloud-authentication/metadata.yaml` is one file holding the array.
- `logs.json`: `overview.description`, `overview.visualization.description`, `overview.key_features.description`;
  `setup.prerequisites.description` renders through `setup-logs.md`. The schema has a defect: a key literally named
  `required` sits inside `setup.properties`, so `setup` itself is optional and `prerequisites` is not required inside it
  (a present `prerequisites` still needs its `description`). `integrations/logs/metadata.yaml` holds four entries
  (systemd journal, Windows events, macOS unified logs, OpenTelemetry).
- `secretstore.json`: `meta.kind` (the slug, matching `/etc/netdata/go.d/ss/<kind>.conf`), optional `meta.description`
  (page description), `overview.description` and optional `limitations`, `setup` (`full_setup`, rendered by
  `setup-secretstore.md`), `collector_configs` (its `summary.operand_format` and `summary.example_operand` feed the
  `SECRETS.md` table; `examples.list[].language` defaults to `text` in the schema but the template uses `yaml`),
  `troubleshooting` required.
- `service_discovery.json`: `meta.kind` (the slug and discoverer registry name), `meta.tagline` (the
  `SERVICE-DISCOVERY.md` table one-liner), optional `meta.description`, `overview.description` with optional
  `how_it_works` and `limitations`, `setup` (`full_setup` only, rendered by `setup-service_discovery.md`), `services`
  (required: `description`, `template_variables`, `examples`; those two lists carry `minItems: 1`, `evaluation` has no
  minimum), optional `verify.checks.list[]`, `troubleshooting` required.

## Catalog and platform schemas

- `deploy.json`: an array of deploy methods for the in-app "Add Nodes" dialog; never rendered to a page.
  `methods[].commands[].command` and `additional_info` may carry the frontend's `{% if $showClaimingOptions %}...{% /if
  %}` tags, stripped by `CUSTOM_TAG_PATTERN` in the clean variant; `clean_additional_info` replaces `additional_info`
  there. `quick_start` orders the dialog; negative hides. `platform_info.group` (`include`, `no_include`, empty) and
  `distro` cross-reference `distros.yml` (`in-app-contract.md`).
- `categories.json`: the recursive `id`/`name`/`description`/`children` tree with the optional `collector_default` flag
  (fallback semantics in `pipeline.md`).
- `distros.json`: describes `.github/data/distros.yml` (`platform_map`, `arch_order`, `include[]` platforms with
  `distro`, `version`, `support_type` enum, `notes`, `bundle_sentry` required) but is never consulted by the generator
  (`gotchas.md`). Its platform object is closed and `packages.type` and `packages.arches` are required inside
  `packages`.
- `taxonomy_collector.json`, `taxonomy_sections.json`, `taxonomy_output.json`: the dormant collector taxonomy
  (`consistency.md`, "The dormant collector taxonomy"). Closed schemas read only by `gen_taxonomy.py`.
