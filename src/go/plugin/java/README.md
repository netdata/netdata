# Java application monitoring

`java.plugin` monitors HTTP requests and HikariCP pools in supported Java applications.
This experimental plugin is available only in source builds.
Review the [build instructions](../../../../packaging/java/README.md) and
[supported applications and setup](collector/java/metadata.yaml) before enabling it.
The integration page is not published while only source builds include the plugin. To publish it, add
`src/go/plugin/java/collector` to `integrations/_common.py` and `integrations/gen_docs_integrations.py`.
Passive JVM monitoring in `apps.plugin` runs independently.

## One job per host

[The plugin command](../../cmd/javaplugin/main.go) hosts a single [V2 collector](collector/java/)
through the [Go Agent](../agent/README.md). Use **Dynamic Configuration** to edit the Java job
or copy the [stock configuration](config/java/java.conf) to `java/java.conf` in the Agent configuration
directory. Set `live_instrumentation` to `true` to inspect and instrument eligible local JVMs.
Set `include` first to choose the applications by JAR file name. Loading can stall requests for
a second or longer. Each instrumented JVM uses additional memory and CPU.

The plugin-level [`java.conf`](config/java.conf) only enables the plugin and its module.

Restart Netdata to apply file changes. A saved UI configuration takes precedence over the file
and replaces the whole job, including `include`. Check the effective settings in the UI.
The plugin requires an Agent that restores saved choices before starting a job. Earlier development
builds used a separate activation file. Its settings are ignored. Set `include` before opting in.

The stock job runs with instrumentation off. Test and configuration preview check settings without
contacting JVMs. Enable and Restart reuse the current settings. The job starts discovery only when
enabled with live instrumentation on.

## From discovery to charts

1. The [runner](collector/java/run.go) opens the per-host journal, restores previously admitted JVMs
   and starts the local HTTPS receiver. The [control loop](collector/java/control.go) starts discovery immediately
   and one minute after each scan finishes. It [reconciles](collector/java/reconcile.go) every scan with the journal
   and [dispatches](collector/java/dispatch.go) one attachment at a time.
2. The [helper client](collector/java/helper.go) invokes `nd-java-monitor` through the fixed `ndsudo`
   commands `java-discover-v1` and `java-attach-v1`. Both executables use the same [protocol](internal/protocol/).
   The [monitor](monitor/) checks eligibility and supervises the
   [Attach client](../../../collectors/java.plugin/NetdataAttach.java) running as the application user.
3. The OpenTelemetry Java agent and [Netdata extension](../../../collectors/java.plugin/extension/)
   export metrics to the receiver. The [ingestion package](collector/java/internal/ingest/) validates
   the expected metrics and prepares intervals for each JVM.
4. Once a second, [collection](collector/java/collect.go) publishes
   [observations](collector/java/write_metrics.go) for the [chart templates](collector/java/charts.yaml).
   The [runtime](../framework/jobruntime/README.md#chart-sample-times) timestamps completed intervals
   on whole-second ticks. The read-only [Java applications Function](collector/java/javafunc/router.go)
   reads a [snapshot](collector/java/func_deps.go) without triggering discovery or attachment.

The collector enforces the opt-in, the application selection and dispatch limits. Treat the Netdata service
account and callers allowed to invoke these `ndsudo` operations as trusted. They can invoke the helper
independently of the job. The helper checks the bundle and target and runs the Attach client as the
application user.

## Stopping monitoring

Save `live_instrumentation: false` to withdraw the opt-in. Disabling the job pauses it and retains
the setting. Both actions stop new dispatches and close the receiver. A load already handed to a JVM
may finish. Restart affected applications to unload the Java agent.
The [journal](collector/java/journal.go) tracks attachment attempts across plugin restarts, including
attempts whose outcome is unknown. This prevents a second load into the same JVM.

Run `java.plugin --status` as the Netdata account to list recorded live JVMs that may need a restart.
This works after monitoring stops. Use `--help` or `--version` for command information.
