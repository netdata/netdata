---
name: packaging-installers
description: Change, review or troubleshoot Netdata kickstart, source installer, updater, Docker deployment or Docker base and builder inputs, Windows MSI, or shared service and logrotate integration. Covers install/update/removal and persistent state. Native packages use packaging-native-packages. Static builds use packaging-static-installer. Publication uses packaging-component-releases.
---

# Installer and deployment lifecycle

Use this skill for developer work on installation owners and their callers. Start with the requested route and
operation, then trace the shared helpers it uses. Read-only review uses source and existing evidence; it does not
run the installation procedures in linked operator docs. Action boundaries remain in `AGENTS.md#skill-selection`.

## Choose the affected contract

| Task | Owners to inspect |
|---|---|
| Source installation or kickstart fallback | `netdata-installer.sh`, `packaging/installer/kickstart.sh`, `packaging/installer/functions.sh` |
| Scheduled/manual Agent updates | `packaging/installer/netdata-updater.sh` and the installer or package manager it invokes |
| Optional DEM pairing, offline inputs or repair | `packaging/installer/netdata-dem-pair.sh`, `packaging/installer/DEM-RUNTIME.md#paired-agent-updates` |
| Docker entrypoint, host setup or image replacement | `packaging/docker/run.sh`, `packaging/docker/README.md#update-your-netdata-docker-container`, `packaging/installer/DEM-RUNTIME.md#docker-host-preparation` |
| Agent Docker base or builder image | `packaging/docker/Dockerfile` selects the stages and `.github/workflows/docker.yml` owns Agent builds and smoke checks. For the input images, use the [helper-images maintainer instructions](https://github.com/netdata/helper-images/blob/master/AGENTS.md). |
| Shared service, IPC or log rotation | `system/systemd/`, `system/logrotate/`, `system/install-service.sh.in`, `docs/netdata-agent/start-stop-restart.md#unix` |
| Windows MSI contents or service | `packaging/windows/package-windows.sh` (installs every CMake component into `/opt/netdata`), `packaging/windows/netdata.wxs.in` (harvests that tree; the service runs as LocalSystem; firewall rules through the WiX Firewall extension, which `install-dependencies.ps1`, `msi-extension.bat`, `wix-installer.sh` and `package.ps1` load together with Util and UI), `windows-build` and `windows-test` in `.github/workflows/build.yml` |
| DEB/RPM dependencies or package hooks | `.agents/skills/packaging-native-packages/SKILL.md`; this skill covers their shared installer/service callers |
| Static build, ELF checks or makeself artifact production | `.agents/skills/packaging-static-installer/SKILL.md`; this skill covers installation/update callers |
| Release identity, signing or public transport | `.agents/skills/packaging-component-releases/SKILL.md`; this skill covers installed lifecycle |

## Trace ownership before changing behavior

1. Map the complete path from entrypoint to installed helper and service. Record which account runs each step,
   which paths it can traverse/execute, how arguments/environment survive privilege elevation, and how callers
   interpret exit statuses. A root-only helper test does not prove access by the service account; a correct child
   failure can still trigger the wrong caller cleanup or fallback. BusyBox hosts (Alpine static) have `su` but no
   `runuser`; DEM pairing's root-to-service-account switch MUST fall back to
   `su -s /bin/sh -c 'exec "$0" "$@"' -- <user> env PATH="$PATH" ...` (`dem_pair_as_user`) and be exercised on Alpine.
2. Separate shipped content from retained configuration, data and runtime ownership records. Inspect the existing
   cleanup and permission owners before changing them. Preserve preexisting prefixes on failed updates, including
   symlinked prefixes; distinguish them from newly created partial installations. For static/source state boundaries,
   use `packaging/makeself/README.md#state-permissions-during-updates` and its linked regression tests.
3. Keep companion coordination around the normal installation owner. Determine the required failure/retry behavior
   before adding rollback machinery; pairing alone does not require a second Agent installer or executable backup
   framework. Use the documented DEM transaction and execution boundaries from the paired-update owner above.
4. Trace service changes beyond the component hook. Changes to PID or IPC paths also affect logrotate,
   installer/uninstaller and legacy service readers. Test custom accounts and IPC configuration when affected.
   Directory ownership checks: `.agents/skills/packaging-native-packages/SKILL.md#validate-at-the-relevant-layer`.
   For logrotate, verify a fresh record reaches the new inode without restarting the Agent or signalling
   unrelated child processes.
5. Treat the Docker image, persistent volumes and host policy as separate lifetimes. The DEM image supplies the
   runtime as a preload. Inspect the image, service identity and mounts before evaluating an image replacement.
   `packaging/docker/README.md#enable-dem-in-docker` owns deployment and updates.
   `packaging/installer/DEM-RUNTIME.md#docker-host-preparation` owns policy setup. Preserve the service identity and
   machine-ID mapping used by stored history.

## Validate the affected path

- Start with focused fixtures that execute shipped helpers and callers. Select by the behavior changed:
  `packaging/installer/tests/test_static_install_callers.py`, `packaging/installer/tests/test_dem_pair.py`,
  `packaging/installer/tests/test_updater_dem.py`, `packaging/installer/tests/test_updater_artifacts.py`, or
  `packaging/installer/tests/test_dem_runtime_host.py`. Do not recreate the installer in a test or claim a fixture
  establishes a full package transaction or real service restart.
- Kickstart runs on macOS and FreeBSD (BSD grep/sh) and BusyBox hosts, but most kickstart fixtures run only on
  Linux. Keep `grep -E`/`sed` expressions POSIX (inside brackets `\` is literal: put `]` first and `-` last) and
  run validator fixtures under each grep, as `test_kickstart_claim_url.py` does in the `macos-posix` CI job.
- For an authorized lifecycle test, use a disposable target with the relevant kernel/service policy. Record exact
  artifact identities and distinguish public artifacts from locally modified candidates. Pin Docker image digests
  when tags may move. Follow the user's normal installation/update entrypoint and retain its prerequisites.
- Cover the affected transitions: fresh versus enrolled, running versus deliberately stopped, update/retry, and
  removal/reinstallation. Check configuration/history and ordinary monitoring as well as the optional component.
  A successful installer exit or active service is not sufficient: run a fresh workload through the installed
  service account, and inspect errors during the observation window instead of waiting only for eventual success.
- Windows MSI: a PR that touches build files uploads an unsigned `windows-x86_64-installer` artifact from
  `windows-build`. Read its File table, or install it on a disposable Windows host with
  `msiexec /qn /i netdata-x64.msi NDDRVINST=0`, then check the service account, the installed tree and the
  `Netdata/Collectors` event channel; for a firewall rule, `Get-NetFirewallRule` with its application filter after
  install, upgrade and uninstall. In CI, `windows-test` installs that MSI, checks the Agent's linking and the
  `ha.plugin.exe` rule (`.github/scripts/windows-ha-firewall-check.ps1`), then uninstalls it and checks the rule is
  gone; it does not test an upgrade or a second Windows version. It also installs the same MSI again and checks that
  the Agent keeps its PID (`.github/scripts/windows-reinstall-check.ps1`): in that maintenance run no component changes,
  so custom actions in `netdata.wxs.in` that stop or remove something need a condition. Selected Go packages run on
  Windows in `Go Windows tests (src/go)` (`src/go/docs/ci-tests.md`).
- For plugin shutdown/drain checks, reproduce the deployment's signal delivery. `systemctl stop` can signal the
  whole control group and hide a defect in Agent-owned child cleanup; Docker normally signals the main process.
  Prove queued data was absent before stopping and persisted before the next periodic flush, then verify it after
  restart. Record child exit disposition separately from data retention.
- Preserve the target's security policy while diagnosing failures. Record actual process credentials, confinement
  and sandbox evidence when making those claims; evidence distinctions are owned by
  `.agents/skills/packaging-component-releases/sre-handoff.md#packaging-review-and-first-publication`.
  Correlate service logs and policy denials before assigning a shared startup failure to a component.
- Reuse valid evidence for unchanged paths. Scope architecture/platform checks to affected binaries, ABIs, scripts
  and host policies; report untested routes. Repeat a full matrix only when changed contracts or evidence gaps
  warrant it.

Capture reusable discoveries under `AGENTS.md#knowledge-capture`. Keep task evidence under
`<repo>/.local/audits/installers/`; linked operator docs remain the owners of installation commands and behavior.
