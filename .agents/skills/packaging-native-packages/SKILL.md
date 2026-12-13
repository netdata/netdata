---
name: packaging-native-packages
description: Change, review or troubleshoot native DEB/RPM packages, add or retire a distro, or diagnose a package-builder image. Covers CPack dependencies, versioned payloads, account creation, scriptlets and installed ownership. Repository submission uses packaging-component-releases. Static builds use packaging-static-installer.
---

# Native Package Changes

Use this skill for the repository's CPack DEB/RPM packages. Static artifacts and their build checks use
`.agents/skills/packaging-static-installer/SKILL.md`; collector runtime behavior uses
`.agents/skills/collectors-authoring/SKILL.md`.

Review and diagnosis start from source and existing artifacts. Loading this skill does not authorize package
installation, service changes or publication. An authorized test transaction SHOULD use a disposable target matching
its distro; a build request alone does not authorize installing packages on the workstation.

## Choose The Affected Contract

| Task | Read |
|---|---|
| Add or retire a distro, or change a package-builder image | `./SKILL.md#distro-support-and-builder-images` |
| Add a component or change default plugin delivery | `./SKILL.md#preserve-dependency-policy`; component registry and plugin install rules |
| Add a script- or data-only package, or change a package's architecture | `./SKILL.md#package-architecture` |
| Package a versioned runtime or helper | `./SKILL.md#versioned-payloads` and the component recipe |
| Diagnose a missing account or wrong installed owner | `./SKILL.md#account-creation-and-payload-ownership`; selected scriptlets and transaction log |
| Investigate source/updater callers or shared service integration | `.agents/skills/packaging-installers/SKILL.md`; package hook semantics stay here |
| Reproduce a published package transaction | `./SKILL.md#transaction-inputs` |
| Package a plugin that needs a capability the service lacks | `./SKILL.md#service-capabilities-for-a-plugin` |
| Validate a native packaging change | `./SKILL.md#validate-at-the-relevant-layer`; metadata and transaction evidence |

## Source Owners

- `packaging/cmake/Modules/Packaging.cmake`: package names, dependency strengths, distro predicates, scriptlet
  selection, file attributes and component registry.
- `packaging/cmake/Modules/NetdataOSRelease.cmake`: distro family/version detection, including test release overrides.
- `packaging/cmake/Modules/NetdataOptions.cmake` and the affected plugin module under `packaging/cmake/Modules/`:
  feature defaults and component install rules.
- `packaging/cmake/pkg-files/deb/` and `packaging/cmake/pkg-files/rpm/`: maintainer scripts; open the selected file,
  including templates, instead of inferring behavior from its name.
- `packaging/build-package.sh`, `.github/workflows/packaging.yml` and `.github/scripts/pkg-test.sh`: native build,
  install test, and publication orchestration.
- `packaging/runtime-check.sh`: runtime artifact checks, including executable presence and selected plugin privileges.

## Distro Support And Builder Images

1. Use `packaging/PLATFORM_SUPPORT.md#currently-supported-platforms` and the active `include` entries in
   `.github/data/distros.yml` to identify support, package format, architectures, builder revision, target
   distro base image, and repository destination. For a retirement, review `.github/workflows/platform-eol-check.yml`,
   retained distro entries, and any supported branch that still uses the image.
2. From the Agent root, generate the full native matrix with `python3 .github/scripts/gen-matrix-packaging.py 0`
   and the repo-config matrix with `python3 .github/scripts/gen-matrix-repoconfig.py`. Both require
   `ruamel.yaml`. The native workflow builds in the versioned helper image and tests the packages in
   the distro base image. `.github/workflows/repoconfig-packages.yml` uses that base image to build repo-config packages.
3. Use the [helper-images maintainer instructions](https://github.com/netdata/helper-images/blob/master/AGENTS.md)
   for Dockerfiles, cross-platform builds, and publication. For a new native lane, verify its exact tag and
   platform in the registry pulled by `.github/workflows/packaging.yml` before enabling the lane. Record the
   image digest, Agent revision, generated matrix entries, and the affected package build and install results.
   Check helper image builds when changing the shared `packaging/check-for-go-toolchain.sh` script.

## Preserve Dependency Policy

- A preferred runtime collector or an enabled build option MUST NOT, by itself, promote its native package to a main
  package hard dependency. Determine the component's established installation policy before editing dependencies.
- For optional hardware integrations such as IPMI, preserve the main package's `Suggests` policy. The plugin can be
  built and available without being required by the main package. Operator setup MUST say when separate installation
  is required; collector metadata and its hand-maintained README are the documentation owners.
- Check dependency direction: `CPACK_COMPONENT_PLUGIN-IPMI_DEPENDS` and the plugin's dependency on `netdata` do not
  mean that `netdata` requires the plugin. Inspect the main DEB/RPM dependency lists separately.
- Preserve weak-dependency tiers. `NETDATA_RPM_HAVE_WEAK_DEPS` and `NETDATA_RPM_PLUGIN_SUGGESTS` own the RPM policy;
  optional suggestions are omitted on unsupported tiers, not promoted to hard requirements. The fallback for
  selected recommended components is a separate policy in `packaging/cmake/Modules/Packaging.cmake`.
- Preserve package-family conventions: the DEB suggestions list and conditional, versioned RPM suggestions have
  different forms. Validate both with the feature enabled and disabled; do not impose symmetry without evidence.

## Package Architecture

- Every Agent package MUST be built for its lane's architecture, including script- and data-only packages: no DEB
  `Architecture: all` and, by the same convention, no RPM `noarch`. `packaging/cmake/Modules/Packaging.cmake` states
  the rule at its DEB options. `all`/`noarch` fits only a package built once per distribution, such as the
  `packaging/repoconfig/` packages.
- Failure mode: all DEB lanes of a distribution upload into one repository directory, so an `all` package arrives from
  each lane under one filename with different bytes (build-time archive timestamps). The signed index keeps one copy,
  a cache can keep serving another, and APT fails with a size or hash mismatch.
- Moving an installed package between `all` and the native architecture is a normal APT upgrade; validate such a
  change with a real transaction from the previous package.

## Versioned Payloads

- Model the three dependency edges separately. In DEM the Agent recommends the plugin, the plugin suggests the
  optional browser runtime, and the runtime requires the exact final plugin version. Hook capabilities separately
  establish which already-installed helper can drain before unpack or erasure.
  The suggestion records the relationship for package-manager retention decisions without installing the browser
  for every plugin user. Check effective DEB and RPM metadata, including the RPM tier without weak dependencies.
- Follow the established release model. DEM is an optional Agent CPack component with explicit verified staging;
  `packaging/dem-runtime/native/README.md` owns identity checks, epoch migration and the runtime-only second pass.
  Do not add a second version encoder or native publisher. Validate package epoch/revision/suffix behavior and
  staged/requested identity mismatch using `packaging/dem-runtime/native/tests/test_recipe.py`.
- A genuinely standalone CPack project still needs staged format, root, architecture and version validation before
  `project()`. Its numeric project version must preserve complete release/revision identity in emitted packages.
- If hooks call an installed helper, require its capability at each phase that needs it, including before unpack
  and before erasure. Pre-install hooks cannot rely on files that the incoming package has yet to install.
  Keep package-owned files distinct from persistent application state. Check that packaging preserves any bound
  executable bytes, relative links and modes in the extracted DEB and RPM.
- Test fresh install, upgrade, reinstall/retry, removal and combined Agent/payload removal using real transactions
  on the supported hosts. For service hooks, check prior running/stopped state, service policy and the service
  user's actual runtime status. A failed RPM `%posttrans` can leave the package installed while the feature is
  unavailable. Debian can leave configuration pending for retry. The DEM recipe initially requires live systemd.
  Its documented commands and package-manager differences are in `packaging/dem-runtime/native/README.md`.
- Check the main Agent's service action as well as component hooks: an earlier package can change the state the
  component observes. DEB tests MUST distinguish stopped upgrades from installation after removal; dpkg retains
  the prior configuration version after a non-purge removal. Keep Debian helper mask and `policy-rc.d` handling.
  Exercise `packaging/cmake/pkg-files/deb/netdata/postinst` through shell fixtures and real transactions to verify
  the distribution helpers, administrator masks and package ordering.

For repository submission, managed archives or an SRE release handoff, use
`.agents/skills/packaging-component-releases/SKILL.md`.

## Shared Data Ownership

- Move a shared payload as one component, including attribution, and test the transfer from a real older package.
  `packaging/cmake/Modules/NetdataTopologyIPIntel.cmake` owns stock installation;
  `packaging/cmake/Modules/Packaging.cmake` owns its native dependencies. Removal of either consumer MUST leave
  data required by the other consumer available.
- Check emitted package headers, not just generated CPack variables. CPack RPM has no per-component license field;
  the data-only template `packaging/cmake/pkg-files/rpm/ip-intel-data.spec.in` supplies its license while retaining
  generated identity, conflict and file lists. A global license change would affect unrelated components.

## Transaction Inputs

- For a historical version, inspect the package manager's complete resolved Netdata package set, including epochs
  and companion versions. Requesting only the Agent/plugin/runtime can select newer auxiliary packages; distinguish
  an invalid starting installation from a production dependency defect.
- Use the normal repository configuration and updater prerequisites when claiming updater coverage. A signed
  hand-written repository entry can prove direct installation without proving the normal updater path. Trace
  `packaging/installer/netdata-updater.sh` and the distro's repo-config package.
- Record actual package-manager ordering and final service state. Agent-first and runtime-first requests do not
  force opposite unpack/configure orders. Compare component-only and unenrolled Agent controls when the failing
  behavior could belong to a shared package or service owner.

## Account Creation And Payload Ownership

- A payload naming the `netdata` account MUST have a working account-creation and transaction-ordering path on its
  target distro. A successful package build does not prove the account exists when RPM installs the payload.
- Treat `NETDATA_RPM_USER_POST`, `NETDATA_RPM_HAVE_SYSUSER` and `NETDATA_RPM_USER_PREDEP` as related but distinct
  decisions. Check the selected user scriptlet, its dependencies and the consuming payload's `Requires(pre)` together.
  DEB packages use their `Pre-Depends` and `packaging/cmake/pkg-files/deb/user/postinst` path.
- Distinguish an installed `systemd-sysusers` command from RPM's automatic sysusers integration. The explicit
  `packaging/cmake/pkg-files/rpm/user/post.create-user` script can invoke that command even when RPM's native hook is
  disabled. Upstream RPM capability or a newer RPM version does not establish downstream distro policy.
- Preserve verified exceptions in `packaging/cmake/Modules/Packaging.cmake`: EL uses explicit account creation;
  Fedora's native-hook predicate and SUSE's user/group provides follow different paths. Do not copy a Fedora cutoff to
  EL or add a future distro version cutoff without evidence that its package transaction supports the hook.
- For a new distro predicate, inspect that distro's packaging source or macros and validate the actual transaction.
  Keep existing explicit creation until the replacement is demonstrated; record unavailable evidence as a limitation.
- When install logs report a missing account, a scriptlet failure or fallback to `root`, investigate ordering before
  weakening ownership checks. Verify final mode and user/group names, including setuid/capabilities where applicable.

## Service Capabilities For A Plugin

- A capability that `netdata.service` does not grant MUST be added to the unit. Neither a file capability nor the
  setuid bit can exceed the unit's `CapabilityBoundingSet`; `packaging/runtime-check.sh` checks file capabilities
  against it.
- Ship the grant as a drop-in owned by the plugin's component. `packaging/cmake/Modules/NetdataPluginEbpfProfiler.cmake`
  stages `netdata.service.d/ebpf-profiler.conf` next to the unit for native packages and in the service toolbox for
  source and static installs, where `system/install-service.sh.in` installs it with the unit.
- A running Agent keeps the bounding set it started with. The plugin's scriptlets MUST reload systemd and SHOULD
  restart the Agent only when the running process lacks the capability (`CapBnd` of the unit's `MainPID`).
  Validate in a container that runs systemd: fixture tests do not execute `systemctl`.

## Validate At The Relevant Layer

1. Inspect generated `CPackConfig.cmake` and, when available, the built package metadata. Test the main-to-plugin
   dependency separately from the plugin-to-main dependency, component inclusion and installed file paths.
2. For a changed predicate, cover both sides of its boundary and affected distro families. Include feature opt-outs
   and weak-dependency tiers when relevant; generated metadata fixtures do not execute package-manager scriptlets.
3. For account ordering or ownership fixes, use a fresh disposable target without a preexisting `netdata` account.
   Exercise the generated package/scriptlets in a real transaction and inspect the final owner and mode. An existing
   account can hide the failure. Add upgrade/removal evidence when those paths change.
4. Separate configure, build, transaction and runtime failures in CI. Read the failing step and diagnostics before
   changing compiler flags or relaxing runtime assertions. Report fixture checks and actual package transactions as
   different evidence; neither alone establishes all supported architectures.
5. For shared systemd unit changes, check `system/systemd/tmpfiles.conf.in` and the Agent's startup ownership together.
   `RuntimeDirectory` ownership follows the unit's startup user, which differs from the Agent's runtime user.
   Verify missing-directory first start and restart with surviving IPC files under enforcing SELinux; do not remove
   endpoint lock files to avoid an ownership failure, because that can break lock exclusion.

The focused delivery suites provide examples for dependency, account-ordering metadata, component staging and
privileges: `packaging/installer/tests/test_ipmi_delivery.py` (setuid) and `test_wmi_delivery.py` (a file capability
without a setuid fallback). From the repository root, with Python 3, Bash and CMake supporting the RPM packaging
configuration on `PATH`:

```bash
python3 -m unittest discover packaging/installer/tests 'test_*ipmi*.py' -v
python3 -m unittest discover packaging/installer/tests 'test_*wmi*.py' -v
```

`.github/workflows/installer-tests.yml` (`ipmi-delivery`, `wmi-delivery`) owns the test-tool setup. Use its CMake
requirement when reproducing CI; missing CMake skips the metadata test class. Check for skips before reporting
coverage. These tests use temporary fixtures and do not prove a real DEB/RPM install transaction.

For a real transaction of one component without a full Agent build, configure the same fixture project with a prebuilt
binary, limit `CPACK_COMPONENTS_ALL` in the generated `CPackConfig.cmake` and run `cpack`. Keep a second component in
that list: with only one, CPack builds a monolithic package that carries the main `netdata` metadata. Install the
result in a disposable container (`dpkg -i --force-depends`, `rpm -i --nodeps`) to run its scriptlets and check owner,
mode and `getcap`. Those flags also skip the pre-dependencies the scriptlets use, so first create the `netdata` group
(`groupadd --system netdata`, standing in for `netdata-user`) and, for DEB, install `setcap` (`libcap2-bin`); without
the group the DEB `postinst` fails and RPM falls back to `root`. Dependency resolution and the main package still need
a full build or CI.

Capture reusable findings under `AGENTS.md#knowledge-capture`. Keep task logs and generated metadata under
`<repo>/.local/audits/native-packages/`; do not copy incident history into this skill.
