# Java application monitoring

`java.plugin` monitors HTTP requests and HikariCP pools in supported Java applications.
This experimental plugin is available only in source builds.
Review the [build instructions](../../../../packaging/java/README.md) and
[supported applications and setup](collector/java/metadata.yaml) before enabling it.
Passive JVM monitoring in `apps.plugin` runs independently.

## One job per host

[The plugin command](../../cmd/javaplugin/main.go) runs a single [V2 collector](collector/java/)
directly through [jobruntime](../framework/jobruntime/README.md#chart-sample-times).
Two requirements shape this design.

- **Local activation.** The root-owned [activation policy](config/java-activation.conf) controls monitoring
  and account exclusions. A single-instance registry entry would still expose job controls through DynCfg.
  The plugin accepts only the read-only [Java applications Function](javafunc/router.go).
- **Interval timing.** The collector publishes completed request counts on whole-second ticks.
  The command passes scheduled timestamps to the job so delayed runs do not put two intervals in one
  Agent storage slot.

## From discovery to charts

1. The [runner](collector/java/run.go) opens the per-host journal, restores previously admitted JVMs
   and starts the local HTTPS receiver. Discovery runs immediately and one minute after each scan finishes.
2. The [collector](collector/java/helper.go) invokes `nd-java-monitor` through the fixed `ndsudo`
   commands `java-discover-v1` and `java-attach-v1`. Both executables use the same [policy reader](consent/)
   and [protocol](protocol/). The [monitor](privileged/) checks eligibility and supervises the
   [Attach client](../../../collectors/java.plugin/NetdataAttach.java) running as the application user.
3. The OpenTelemetry Java agent and [Netdata extension](../../../collectors/java.plugin/extension/)
   export metrics to the receiver. The [ingestion package](collector/java/internal/ingest/) validates
   the expected metrics and prepares intervals for each JVM.
4. Once a second, [collection](collector/java/collect.go) checks the policy and publishes
   [observations](collector/java/write_metrics.go) for the [chart templates](collector/java/charts.yaml).
   The Function reads a [snapshot](collector/java/func_deps.go) without triggering discovery or attachment.

## Stopping monitoring

Setting `activation: off` stops collection. The Java agent remains loaded until the application exits.
The [journal](collector/java/state.go) tracks attachment attempts across plugin restarts, including
attempts whose outcome is unknown. This prevents a second load into the same JVM.

Run `java.plugin --status` as the Netdata account to list recorded live JVMs that may need a restart.
This works after monitoring stops. Use `--help` or `--version` for command information.
