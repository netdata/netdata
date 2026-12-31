# Building the optional Java plugin

This experimental plugin is available only in native x86-64 Linux source builds with glibc. Pass `--enable-plugin-java`
to `netdata-installer.sh` or configure CMake with `-DENABLE_PLUGIN_JAVA=ON`. Both default to off. Static builds and
native packages reject the option.

The source build installs two executables in `plugins.d`. The long-running `java.plugin` receives metrics and publishes
charts. It lists Java processes without privileges within seconds after one starts or ends. Only for a load it invokes
`nd-java-monitor` through the fixed `ndsudo` command `java-attach-v2`, and only for a check before a job shows the launch
option through `java-check-v2`. Metric collection runs every second.

The private bundle lives under `usr/share/netdata/java`.

- `runtime/` and `attach/` run the Attach client as the application user.
- `netdata-java-start.jar` is the launcher for applications that load the agent when they start. It checks the
  application and starts the agent only in supported ones. It contains the checksums of the agent, the extension and
  the settings, and starts nothing when one of them differs. So install the files as the build creates them.
- `start.env` contains the option that adds the launcher to a systemd service.
- `opentelemetry-javaagent.jar` is the upstream agent. Its license and its settings use the same basename with the
  extensions `.LICENSE` and `.properties`. One settings file serves every JVM and contains no secrets.
- `netdata-javaagent-extension.jar` names the exporting process, configures HTTP aggregation and observes HikariCP pools.
- `VERSIONS` records the runtime, agent, extension and protocol versions checked before attachment.
- `remove.sh` removes the bundle. The uninstaller runs it, and `netdata-installer.sh` when it installs a build without
  the plugin over one with it.

The source installer must run as root to set up privileges. It grants `java.plugin` the file capability
`cap_net_bind_service=p`, which needs `setcap` from the `libcap` tools. The plugin receives the exports on the reserved
port 338 of `127.0.0.1`, so that no ordinary account can open it while Netdata is stopped. Without the capability, the
plugin starts and lists JVMs, but jobs with `load: startup` or `load: runtime` fail.

Use a root-owned installation prefix. The helper and every directory above it must be free of symlinks and group or other
write access.

Applications with the launch option need the launcher whenever a JVM starts, also during an update or a removal of
Netdata. [The install script](install-bundle.cmake) replaces each file with a rename and `start.env` last.
[The removal script](remove-bundle.sh) deletes `start.env` first. It keeps `netdata-java-start.jar` while a process
still has the option, because the JVMs that this process starts would end without the file. Remove the option from the
service, restart the application and delete the remaining file. `ls /etc/systemd/system/*.d/netdata-java.conf` lists the
services with the option. The script removes itself last, so the next run of the installer or uninstaller finishes an
interrupted removal.

Three stock configuration files install under `usr/lib/netdata/conf.d`.

- [`java.conf`](../../src/go/plugin/java/config/java.conf) enables the plugin and its module.
- [`java/java.conf`](../../src/go/plugin/java/config/java/java.conf) contains only commented example jobs.
- [`java/sd/jvm.conf`](../../src/go/plugin/java/config/java/sd/jvm.conf) creates one job with `load: never` for each Java
  application.

A job with `load: never` only counts JVMs, so building or installing this plugin does not instrument applications on a
fresh install. Use the matching Agent build for saved configuration restore. Review
[configuration and permissions](../../src/go/plugin/java/README.md) before changing a job or the service
discovery `jvm`.

## Rebuilding the private bundle

The `java-bundle` target downloads a pinned Temurin JDK, Maven, the OpenTelemetry Java agent and its license. CMake
verifies their hashes. Maven resolves the extension's provided dependencies and build plugins using strict checksums and
a private repository in the build tree. These downloads require network access on the first build. Build caches are
trusted and must be private to the builder. The installed helper uses a `jlink` image containing `jdk.attach` and its
dependencies. No host Java or Maven installation is needed.

The plugin maintainers own updates to these inputs. For each change, verify the upstream release and digest, update
[the recipe](build-bundle.cmake), the [extension POM](../../src/collectors/java.plugin/extension/pom.xml) and the
helper's version checks together. Add the version of a new agent to `supportedInstrumentation` in
[the receiver](../../src/go/plugin/java/internal/ingest/http.go) and keep the old ones, because running JVMs keep their
agent. Version the helper commands together with their protocol. Recheck all of the following.

- Compare the generated files from clean and incremental builds. Check that removing a class or service descriptor also
  removes it from the JAR.
- Inspect the private runtime's ELF dependencies and required glibc versions.
- Preserve the [Temurin release](https://github.com/adoptium/temurin21-binaries/releases/tag/jdk-21.0.12.1%2B1) notices
  in `runtime/legal` and the
  [OpenTelemetry release](https://github.com/open-telemetry/opentelemetry-java-instrumentation/tree/c220c0c83d8bdf04be7d41276624dfb83b1c91fd)
  license and embedded `META-INF/licenses` report.
- Run `python3 packaging/installer/tests/test_java_delivery.py -v` on Linux. Verify that a fresh source installation loads
  no agent. Repeat live monitoring tests with isolated applications.
- Replace `java.plugin` with a copy of the same version during collection. A copy loses the file capability, so grant it
  again with `setcap cap_net_bind_service=p java.plugin`. Check that restarting Netdata restores application metrics
  without a second agent load in the running JVM.

## Running the standalone Java tests

After building `java-bundle`, run these checks from the source root in Bash. Set `bundle` to the absolute path of the
target directory in your build tree. The tests use the downloaded JDK and compile dependencies. They start their own
JVMs. They do not attach to a running application or require root.

```bash
bundle="$PWD/build/java-bundle"
jdk="$bundle/tools/jdk-21.0.12.1+1"
deps=$(find "$bundle/maven-repository"/{io/opentelemetry,com/zaxxer,net/bytebuddy,org/slf4j} -name '*.jar' | paste -sd: -)
classes="$bundle/launcher:$bundle/install/attach:$bundle/extension-build/classes:$deps"
"$jdk/bin/javac" --add-modules jdk.attach -cp "$classes" \
    -d "$bundle/checks" src/collectors/java.plugin/tests/*.java
"$jdk/bin/java" -cp "$bundle/checks:$classes" NetdataAttachTest
"$jdk/bin/java" -cp "$bundle/checks:$classes" org.netdata.start.LauncherTest
"$jdk/bin/java" -cp "$bundle/checks:$classes" org.netdata.javaagent.ProcessIdentityTest
"$jdk/bin/java" -cp "$bundle/checks:$classes" org.netdata.javaagent.HttpViewsTest
"$jdk/bin/java" -cp "$bundle/checks:$classes" org.netdata.hikari.PoolObserverTest
```
