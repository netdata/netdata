# Building the optional Java plugin

This experimental plugin is available only in native x86-64 Linux source builds
with glibc. Pass `--enable-plugin-java` to `netdata-installer.sh` or configure CMake
with `-DENABLE_PLUGIN_JAVA=ON`. Both default to off.
Static builds and native packages reject the option.

The source build installs two executables in `plugins.d`. The long-running `java.plugin`
receives metrics and publishes charts. It invokes `nd-java-monitor` through the fixed
`ndsudo` commands `java-discover-v1` for process discovery and `java-attach-v1` for
supervised attachment. When enabled, discovery runs on startup and one minute after each scan finishes.
Metric collection runs every second.

The private bundle lives under `usr/share/netdata/java`.

- `runtime/` and `attach/NetdataAttach.class` run the Attach client as the application user.
- `opentelemetry-javaagent.jar` is the upstream agent. Its license and configuration template
  use the same basename with the extensions `.LICENSE` and `.properties`.
- `netdata-javaagent-extension.jar` configures HTTP aggregation and observes HikariCP pools.
- `VERSIONS` records the runtime, agent, extension and protocol versions checked before attachment.

The source installer must run as root to set up privileges. Use a root-owned
installation prefix. The helper and every directory above it must be free of
symlinks and group or other write access.

Two stock configuration files install under `usr/lib/netdata/conf.d`.

- [`java.conf`](../../src/go/plugin/java/config/java.conf) enables the plugin and its module.
- [`java/java.conf`](../../src/go/plugin/java/config/java/java.conf) holds the Java job.

The stock job leaves live instrumentation off, so building or installing this plugin does not instrument
applications on a fresh install. Use the matching Agent build for saved configuration restore. Review
[configuration and permissions](../../src/go/plugin/java/README.md) before opting in through the UI or the user
configuration file.

## Rebuilding the private bundle

The `java-bundle` target downloads a pinned Temurin JDK, Maven, the OpenTelemetry
Java agent and its license. CMake verifies their hashes. Maven resolves the
extension's provided dependencies and build plugins using strict checksums and
a private repository in the build tree. These downloads require network access
on the first build. Build caches are trusted and must be private to the builder.
The installed helper uses a `jlink` image containing `jdk.attach` and its dependencies.
No host Java or Maven installation is needed.

The plugin maintainers own updates to these inputs. For each change, verify the
upstream release and digest, update [the recipe](build-bundle.cmake), the
[extension POM](../../src/collectors/java.plugin/extension/pom.xml) and the
helper's version checks together. Version the helper commands together with
their protocol. Recheck all of the following.

- Compare the generated files from clean and incremental builds. Check that
  removing a class or service descriptor also removes it from the JAR.
- Inspect the private runtime's ELF dependencies and required glibc versions.
- Preserve the [Temurin release](https://github.com/adoptium/temurin21-binaries/releases/tag/jdk-21.0.12.1%2B1)
  notices in `runtime/legal` and the [OpenTelemetry release](https://github.com/open-telemetry/opentelemetry-java-instrumentation/tree/c220c0c83d8bdf04be7d41276624dfb83b1c91fd)
  license and embedded `META-INF/licenses` report.
- Run `python3 packaging/installer/tests/test_java_delivery.py -v` on Linux.
  Verify a fresh source installation leaves monitoring off. Repeat live
  monitoring tests with isolated applications.
- Replace `java.plugin` with a copy of the same version during collection.
  Check that restarting Netdata restores application metrics with the original
  state file and no second agent load in the running JVM.

## Running the standalone Java tests

After building `java-bundle`, run these checks from the source root in Bash.
Set `bundle` to the absolute path of the target directory in your build tree.
The tests use the downloaded JDK and compile dependencies. They do not attach
to a running application or require root.

```bash
bundle="$PWD/build/java-bundle"
jdk="$bundle/tools/jdk-21.0.12.1+1"
deps=$(find "$bundle/maven-repository"/{io/opentelemetry,com/zaxxer,net/bytebuddy,org/slf4j} -name '*.jar' | paste -sd: -)
classes="$bundle/install/attach:$bundle/extension-build/classes:$deps"
"$jdk/bin/javac" --release 17 --add-modules jdk.attach -cp "$classes" \
    -d "$bundle/checks" src/collectors/java.plugin/tests/*.java
"$jdk/bin/java" -cp "$bundle/checks:$classes" NetdataAttachTest
"$jdk/bin/java" -cp "$bundle/checks:$classes" org.netdata.hikari.PoolObserverTest
```
