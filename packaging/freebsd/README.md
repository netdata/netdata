# Building FreeBSD packages

The [FreeBSD packages workflow](../../.github/workflows/freebsd.yml) builds an unsigned amd64 Agent
candidate for the FreeBSD 15 ABI. It runs independently of the Linux and Windows jobs. Each build
retains one tested package and its evidence in Actions for 14 days.

## Release inputs

Automatic builds are **off by default**. On pull requests the FreeBSD workflow runs only unit and
syntax checks. Manual dispatch and reusable workflow calls can produce downloadable artifacts without
enabling automatic builds.
Before creating artifacts, have release engineering review redistribution of the dashboard and bundled
inputs, privileged helpers and artifact retention.

To qualify automatic builds, set the repository variable `FREEBSD_AUTO_BUILD` to exactly `true`.
Only successful upstream dispatches of [Build](../../.github/workflows/build.yml) are eligible. Clear the
variable to stop new automatic jobs and separately cancel any already queued. Automatic builds use the
default branch recipe, including for a maintenance release cut from an older branch.

1. Look up the triggering run and attempt, including the distribution job and the successful stable or nightly
   publisher. Reject superseded attempts. A partial rerun may reuse a successful distribution job. Require
   one unexpired `dist-tarball` created during that job and download it by artifact ID. Read the bounded
   `packaging/release-info` stamp from that run's `dist-tarball`. The branch head can advance after
   [Release](../../.github/workflows/release.yml) freezes the source commit.
2. Fetch `Manifest` and `Manifest.sig` from the exact version under
   `https://artifacts.netdata.cloud/<channel>/<version>/`. Verify with the pinned Netdata package keyring.
   Require a single matching entry with the same digest as the triggering run's source archive.
3. Verify the archive length, SHA-256, root, release stamp and `packaging/version` before using its contents.
   [release.py](release.py) owns these checks. A successful build of a PR does not trigger a package.

## Rebuild a published version

In **Actions → FreeBSD packages → Run workflow**, select the reviewed recipe ref. Enter the complete
published version, including the leading `v`, and the 40-character Agent commit from its release stamp.
For a nightly, the tag in the nightlies repository refers to a different repository. Use the Agent commit.

| Source version | Revision | Candidate |
|---|---:|---|
| `v2.13.1` | 0 | `netdata-2.13.1.pkg` |
| `v2.13.1` | 1 | `netdata-2.13.1_1.pkg` |
| `v2.13.0-654-nightly` | 0 | `netdata-2.13.0.654.pkg` |

A packaging-only change to a previously distributed version needs a higher revision. An unchanged retry can
use the same revision. Do not overwrite a published package with different bytes under the same identity.
A nightly based on an older minor or patch release can sort below the current stable package.
When Build skips both release publishers, as it does for release candidates and development snapshots,
the package job is skipped. Missing or inconsistent publisher results fail the checks.

## Build and verification

[build.sh](build.sh) runs on a fresh Ubuntu 24.04 x86-64 runner with KVM. The host prepares both Go modules
on case-sensitive storage (Go imports both `Microsoft` and `microsoft`), checks zero-fuzz patch application
and stages the verified distfiles. It starts a disposable FreeBSD 15.1 ZFS guest with four vCPUs and 10 GiB of RAM. Only public build inputs enter the guest.

- [port.py](port.py) creates the overlay from the verified source layout. Older releases require the
  system dlib patch. Releases with the Go implementation omit the retired standalone ioping files.
  The host reads the SQLite version, archive number, year and SHA-256 from the signed release's
  `packaging/cmake/Modules/NetdataSQLite.cmake`. It verifies the ZIP from `www.sqlite.org` before
  generating `distinfo`. The offline build supplies the unpacked sources directly to CMake.
  The recipe keeps the dashboard, ML, Go, scripts.d and native collectors and excludes python.d.
- [user-data](user-data) reboots the VM once when a first-boot update changes the installed kernel.
  [guest.sh](guest.sh) bootstraps signed quarterly packages and builds with Poudriere in test mode.
  The [queue hook](check-dependencies.sh) allows only `net-mgmt/netdata` to build from source. It checks
  the names and hashes of the selected binaries against [quarterly.lock](quarterly.lock) before compilation.
  The guest checks them again after the install test. Compilation uses locally prepared distfiles.
- A clean clone installs the result. Checks cover package metadata, checksums, dependencies, samples,
  installed helper permissions, component versions, CLI, dashboard, numeric CPU, RAM and uptime rows,
  the live API version and shutdown. The jail also replaces the package twice, once with a running,
  boot-disabled Agent and once with a stopped, boot-enabled Agent. The resulting `service_upgrade=pass`
  receipt requires both checks. A same-version replacement verifies a PID change independently of version.
  Require a zero exit and **empty output** from `pkg check -qnds netdata` before and after replacement.
  FreeBSD pkg 2.9.2 can report a missing dependency and library with a successful exit. Finally start the Agent,
  delete the package and verify that the package, daemon and collectors are gone.
- [export.py](export.py) reads only four expected regular files from the result disk and checks the package
  digest, QA receipt, ABI, origin, version, prefix and Python exclusion before upload.
- [candidate.py](candidate.py) records the package SHA-256, ABI, channel, source and recipe commits, package run
  and attempt, upstream Build run, attempt and distribution artifact ID when triggered, and evidence hashes.
  Manual selections have no associated Build attempt. Recheck the current attempt and artifact ID
  before using the package.

Download the run artifact and check `sha256sum -c SHA256` in the extracted directory. The receipt detects
corruption. It is not a package signature. Inspect the remaining files before reusing a candidate.

| Evidence | Contents |
|---|---|
| `candidate.json` | Exact candidate and evidence to authorize independently |
| `source.txt` | Agent and recipe commits, version, revision, archive, toolchain, ports and VM identities |
| `Manifest`, `Manifest.sig` | Signed upstream **source** manifest and detached signature |
| `distinfo` | Sizes and SHA-256 values of source, Go vendor tree, SQLite and dashboard archives |
| `packages.txt` | Dependency package filenames and digests from the Poudriere repository |
| `qa.txt` | Guest and jail versions, package checks, runtime samples and stage timings |

## Service behavior during direct package upgrades

The package installs a [per-package trigger](overlay/files/netdata-upgrade.ucl.in) and a
[service helper](overlay/files/pkg-upgrade.in). They run inside the target system after file replacement,
without kickstart or an OPNsense plugin. An ordinary install script can have its child processes reaped
by pkg. The trigger checks pkg's per-package upgrade flag and restricts service actions to live installs.

| Before a normal `pkg upgrade netdata` or local `pkg install ./netdata-….pkg` | With the default pkg settings |
|---|---|
| Fresh install | Leave the service stopped and disabled by default |
| Running under rc, even if disabled at boot | Run `onestop` then `onestart` only on success. Check for a new PID, CLI pong and the installed version |
| Stopped, even if enabled at boot | Leave it stopped |

Boot settings are never rewritten. The check uses the local CLI so custom web ports work. Treat forced
reinstallation as a replacement. A repository upgrade still requires pkg to select a newer package.

- The rc script waits up to 30 seconds for the Agent and its direct children to exit after TERM.
  Set `netdata_stop_maxwait` in `rc.conf` to a longer interval in seconds if shutdown needs more time.
  On timeout, rc sends KILL to survivors and waits up to five more seconds. If it cannot confirm exit,
  the package helper reports failure and skips startup.
- With `HANDLE_RC_SCRIPTS=yes`, pkg owns service actions and can start a stopped, enabled service.
  The helper reads the standard pkg configuration and inherited overrides via `pkg-static config`.
  A separate configuration file passed only to the outer command with `-C` may differ.
- This requires normal live package transactions with scripts, per-package triggers and pkg installed
  inside the target. The helper also checks `PKG_TRIGGERS_ENABLE` because pkg 2.8.4 can still invoke
  per-package triggers when disabled. For `pkg -r`, `pkg -c`, disabled scripts or triggers, or `pkg add`,
  verify the service separately. Disable scripts for an externally entered chroot, which lacks the
  `pkg -c` marker. When the os-netdata template is present the helper defers to the plugin. This does not
  prevent the package manager from replacing a vendor package.
- A trigger error can leave the package installed and pkg can still exit successfully. Check
  `service netdata onestatus`, `netdatacli ping` and `netdatacli version` against `netdata -v`.
  Review the Agent logs and configuration before retrying `service netdata onerestart` for a service
  that was running. Verify the live version independently in any installer.

## Direct removal

On a live FreeBSD system with the default pkg configuration and scripts enabled, the
[pre-deinstall hook](overlay/pkg-pre-deinstall) asks rc to stop a running Agent before its files disappear.
A package replacement leaves this to the upgrade trigger. The removal hook also leaves explicit
`HANDLE_RC_SCRIPTS=yes` policy to pkg. It preserves modified configuration, persistent data and boot settings.
An enabled service can start on a subsequent boot after reinstallation. Older packages lack the hook.
Stop the Agent manually before removing an older package or disabling scripts. A script error can still
leave files removed. Check for remaining Agent and collector processes independently of the exit status.

## Maintenance and failure diagnosis

- Run `python3 -m unittest discover -s packaging/freebsd/tests` at the repository root with Python 3.12+,
  tar and either `sha256` or `sha256sum`. Run actionlint on the workflow, Bash syntax checks on the host
  script and sh syntax checks on the guest scripts. After changing the recipe, VM or toolchain, test
  both release channels on hosted runners.
- If KVM is unavailable, retry on a new runner. Install QEMU before granting the runner access to the
  device. The guest checks the installed and running kernels before starting Poudriere.
- A signature, checksum or release identity failure blocks the build. Verify the published version and
  review key rotation independently before changing the keyring pin. If the triggering artifact has
  expired, use the manual path with the exact source identity.
- Update the ports commit and archive SHA-256 together. Check the VM digest, Go version and dashboard pin
  in the host script and workflow and the ports digest in the guest. If the SQLite declarations change
  format, update the literal parser and its release fixtures together. The ports baseline is [freebsd/freebsd-ports at 55f1a4e](https://github.com/freebsd/freebsd-ports/tree/55f1a4e580a762f9c68eaa6fd6ad8dccf708e9a5/net-mgmt/netdata).
- The jail baseline is `15.1-RELEASE-p8`. Review changes in `guest.sh` as FreeBSD updates the base system.
  First-boot guest updates can differ from the jail. A repeatable build does not guarantee identical bytes.
- Quarterly mirrors rotate packages. If the source queue expands, check the ports snapshot against the
  available binaries. For a dependency mismatch, compare the `NETDATA_FREEBSD_DEP` lines with the signed
  quarterly catalog before updating the lock. Keep one row per archive sorted by filename in the C locale.
  Use `common` for both builds and `dlib` for the extra dependencies when the source uses system dlib.
  Review both profiles and retest after changes. Older builds require access to the pinned binaries.

## Publication boundary

The workflow ends at the Actions artifact. It has read-only repository permissions and no package
signing credentials. Repository publication, installer integration and appliance delivery are separate
changes. An Actions artifact is an unsigned test build. Do not configure production systems to use it.

The tested profile is FreeBSD 15.1-RELEASE-p8 amd64 with pkg 2.9.2. The broader ABI string alone does
not establish compatibility with every 15.x host. For a jail, image, ports or quarterly refresh, obtain the
new signed catalog in an empty database, verify both dependency profiles and archive hashes, update the pins
together, and rerun both builds and clean-jail checks. Preserve the approved inputs before mirrors rotate.

Before distribution, qualify the exact digest on the supported systems and review the privileged helpers,
dashboard redistribution terms, bundled inputs, hardening and upgrade behavior. On OPNsense, the vendor
plugin regenerates the Agent configuration and service flag. The build job cannot qualify that integration.
[Issue 25596](https://github.com/netdata/netdata/issues/25596) tracks deployment and repository work.

## Place in the documentation set

This maintainer guide is the FreeBSD build reference for the repository's `packaging-native-packages` skill.
