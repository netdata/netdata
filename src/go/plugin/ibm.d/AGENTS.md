# IBM.d Plugin Developer Guide

CRITICAL: Never write raw sensitive data to durable artifacts. This includes passwords, API keys, bearer tokens, SNMP communities, private keys, connection strings with embedded credentials, session cookies, community member names, customer names, customer identifiers, personal data, non-private IP addresses that can identify customers, private endpoints, account IDs, and proprietary incident details.

This guide is for developers contributing to the IBM.d plugin. For end-user documentation, see [README.md](./README.md).

## Architecture Overview

`ibm.d.plugin` is Netdata's CGO-enabled plugin for IBM workloads. It ships with collectors for DB2, IBM i (AS/400), IBM MQ, and WebSphere, all implemented with the **IBM.D framework** – a type-safe layer built on top of go.d designed to be AI-assistant friendly.

### Why a Dedicated Plugin?

- **Native libraries** – DB2 connectivity and several IBM APIs require IBM's C client libraries, so the plugin is compiled with `CGO_ENABLED=1`.
- **Predictable code generation** – collectors describe their metrics in declarative YAML; code-gen keeps the runtime, schema, metadata, and docs in sync.
- **Modular architecture** – reusable protocols (OpenMetrics, PMI XML, JMX bridge, MQ interfaces) make it easy to add new IBM collectors without duplicating plumbing.

## Repository Layout

| Path | Purpose |
|------|---------|
| `framework/` | IBM.D collector SDK: base collector, context helpers, generator tooling. See [`framework/README.md`](framework/README.md). |
| `modules/` | All IBM collectors (AS400, DB2, MQ, WebSphere). Each module is self-contained and backed by the framework. |
| `protocols/` | Reusable protocol clients (e.g. PMI XML parser, OpenMetrics client, JMX helper bridge, MQ PCF client). |
| `pkg/` | Shared CGO shims (DB2 ODBC bridge, ODBC helpers) used by multiple protocols/modules. |
| `docgen/` | Tooling to generate docs/config metadata straight from module sources. |
| `metricgen/` | Experimental helper for generating boilerplate metric exports. |

## Auto-Generated Files

The IBM.D plugin uses code generation to keep contexts, documentation, and metadata in sync. Understanding which files are generated vs. editable is crucial for development.

### Generated Files (DO NOT EDIT)

Each module generates these files automatically:

| File | Generator | Source | Purpose |
|------|-----------|--------|---------|
| `zz_generated_contexts.go` | `metricgen` | `contexts.yaml` | Type-safe Go structs for metric contexts |
| `config_schema.json` | `docgen` | `config.go` | Runtime dynamic-configuration schema |
| `README.md` | `docgen` | `contexts.yaml` + `config.go` + `module.yaml` | Module documentation |
| `metadata.yaml` | `docgen` | `contexts.yaml` + `config.go` + `module.yaml` | Netdata integrations metadata |

**⚠️ Warning:** Direct edits to these files will be overwritten on the next `go generate` run.

### Source Files (EDITABLE)

| File | Purpose |
|------|---------|
| `contexts/contexts.yaml` | **Source of truth** for all metrics, charts, dimensions, families, priorities |
| `config.go` | Collector configuration structure (exported to JSON schema by docgen) |
| `module.yaml` | Module metadata (name, description, categories, `ha_identity`: how a job is identified for high availability) |
| All other `.go` files | Module implementation code |

### Regenerating Code

#### Regenerate a Single Module

From the module directory:
```bash
cd modules/as400
go generate ./...
```

This runs both generators:
1. **metricgen** (via `contexts/doc.go`) → regenerates `zz_generated_contexts.go`
2. **docgen** (via `generate.go`) → regenerates `config_schema.json`,
   `README.md`, and `metadata.yaml`

#### Regenerate All Modules

From the plugin root:
```bash
cd src/go/plugin/ibm.d
go generate ./modules/...
```

#### After Regeneration

Always run `gofmt` on generated Go code:
```bash
gofmt -w modules/*/contexts/zz_generated_contexts.go
```

### When to Regenerate

Regenerate after modifying:
- ✅ `contexts/contexts.yaml` (metrics definitions)
- ✅ `config.go` (configuration structure)
- ✅ `module.yaml` (module metadata)
- ❌ Implementation `.go` files (no regeneration needed)

### Verifying Generated Code

1. [Rebuild the plugin](#building-the-plugin) after regeneration.
2. On a test system, install the `plugin-ibm` and `plugin-ibm-libs` CMake components from that build.
3. [Run the module in debug mode](#testing--debugging) using the newly installed binary.

## Building the Plugin

From the repository root, enable the IBM plugin and build it with CMake.

```bash
mkdir -p build-ibm && cd build-ibm
cmake -DENABLE_PLUGIN_IBM=On ..
make ibm-plugin
```

CMake fetches the IBM MQ client libraries during configuration. The `ibm-plugin` target writes `build-ibm/ibm.d.plugin`. Installing `plugin-ibm` places the binary in Netdata's plugin directory. The `plugin-ibm-libs` component supplies the IBM MQ runtime libraries.

## Module Development Workflow

1. Update `contexts/contexts.yaml` and `config.go` (see [Source Files](#source-files-editable)).
2. Run `go generate ./...` in the module directory (see [Regenerating Code](#regenerating-code)).
3. Run `gofmt -w contexts/zz_generated_contexts.go` to format generated code.
4. [Verify the generated code](#verifying-generated-code).
5. Commit changed runtime outputs (`zz_generated_contexts.go` and
   `config_schema.json`) with runtime source changes. Inspect generated
   documentation locally; the post-merge workflow commits `README.md` and
   `metadata.yaml` in its generated-artifact PR.

## Testing & Debugging

Run the plugin in a terminal as the `netdata` user. Adjust the path to match your installation. Replace `MODULE` with the name of a configured collector, such as `db2`.

```bash
sudo -u netdata /usr/libexec/netdata/plugins.d/ibm.d.plugin -d -m MODULE
```

Check the debug output for connection or collection errors. Press Ctrl+C to stop the plugin.

## Contributing Guidelines

1. Review [`framework/README.md`](framework/README.md) for IBM.D framework details.
2. Follow the Go-area rules in [`../../AGENTS.md`](../../AGENTS.md).
3. **Never edit auto-generated files** – see [Auto-Generated Files](#auto-generated-files) section.
4. Always regenerate code after modifying `contexts.yaml`, `config.go`, or `module.yaml`.
5. Run `gofmt` on generated Go files before committing.
6. Commit required generated runtime outputs with runtime changes. Do not stage
   generated documentation; validate it locally and let the post-merge workflow
   create the generated-artifact PR.
7. Each module directory (`modules/<name>/`) contains its own README with module-specific notes.

## Runtime Internals

- The plugin reads `/etc/netdata/ibm.d.conf` for global settings and discovers per-collector jobs under `/etc/netdata/ibm.d/*.conf`.
- Each module provides safe stock health alarms in `src/health/health.d/`.
- The plugin supports dynamic configuration through the Netdata Agent.

For questions or suggestions, open a GitHub issue or reach out on Netdata's community channels.
