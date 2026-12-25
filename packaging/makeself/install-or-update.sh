#!/usr/bin/env bash

# SPDX-License-Identifier: GPL-3.0-or-later

# shellcheck source=/dev/null
. "$(dirname "${0}")"/functions.sh

export LC_ALL=C
umask 002

# Be nice on production environments
renice 19 $$ >/dev/null 2>/dev/null

NETDATA_PREFIX="/opt/netdata"
NETDATA_USER_CONFIG_DIR="${NETDATA_PREFIX}/etc/netdata"
NETDATA_LIB_DIR="${NETDATA_PREFIX}/var/lib/netdata"
# Consumed by install_netdata_dirs in functions.sh.
# shellcheck disable=SC2034
NETDATA_CACHE_DIR="${NETDATA_PREFIX}/var/cache/netdata"
NETDATA_LOG_DIR="${NETDATA_PREFIX}/var/log/netdata"
# Consumed by install_netdata_dirs in functions.sh.
# shellcheck disable=SC2034
NETDATA_CLAIMING_DIR="${NETDATA_LIB_DIR}/cloud.d"

# -----------------------------------------------------------------------------
if [ -d /opt/netdata/etc/netdata.old ]; then
  progress "Found old etc/netdata directory, reinstating this"
  [ -d /opt/netdata/etc/netdata.new ] && rm -rf /opt/netdata/etc/netdata.new
  mv -f /opt/netdata/etc/netdata /opt/netdata/etc/netdata.new
  mv -f /opt/netdata/etc/netdata.old /opt/netdata/etc/netdata

  progress "Trigger stock config clean up"
  rm -f /opt/netdata/etc/netdata/.installer-cleanup-of-stock-configs-done
fi

STARTIT=1
REINSTALL_OPTIONS=""
NETDATA_CERT_MODE="${NETDATA_CERT_MODE:-check}"
NETDATA_CERT_TEST_URL="${NETDATA_CERT_TEST_URL:-https://app.netdata.cloud}"
RELEASE_CHANNEL="nightly"

while [ "${1}" ]; do
  case "${1}" in
    "--dont-start-it")
      # Invocation-only: paired activation also uses this to defer the start.
      STARTIT=0
      ;;
    "--auto-update" | "-u") ;;
    "--stable-channel")
      RELEASE_CHANNEL="stable"
      REINSTALL_OPTIONS="${REINSTALL_OPTIONS} ${1}"
      ;;
    "--preview-channel")
      RELEASE_CHANNEL="preview"
      REINSTALL_OPTIONS="${REINSTALL_OPTIONS} ${1}"
      ;;
    "--nightly-channel")
      RELEASE_CHANNEL="nightly"
      REINSTALL_OPTIONS="${REINSTALL_OPTIONS} ${1}"
      ;;
    "--disable-telemetry")
      NETDATA_DISABLE_TELEMETRY=1
      REINSTALL_OPTIONS="${REINSTALL_OPTIONS} ${1}"
      ;;
    "--certificates")
      case "${2}" in
        auto | system) NETDATA_CERT_MODE="auto" ;;
        check) NETDATA_CERT_MODE="check" ;;
        bundled) NETDATA_CERT_MODE="bundled" ;;
        *)
          run_failed "Unknown certificate handling mode '${2}'. Supported modes are auto, check, system, and bundled."
          exit 1
          ;;
      esac
      shift 1
      ;;
    "--certificate-test-url")
      NETDATA_CERT_TEST_URL="${2}"
      shift 1
      ;;

    *) echo >&2 "Unknown option '${1}'. Ignoring it." ;;
  esac
  shift 1
done

if [ ! "${DISABLE_TELEMETRY:-0}" -eq 0 ] ||
  [ -n "$DISABLE_TELEMETRY" ] ||
  [ ! "${DO_NOT_TRACK:-0}" -eq 0 ] ||
  [ -n "$DO_NOT_TRACK" ]; then
  NETDATA_DISABLE_TELEMETRY=1
  REINSTALL_OPTIONS="${REINSTALL_OPTIONS} --disable-telemetry"
fi

if [ -n "${NETDATA_CERT_MODE}" ]; then
  REINSTALL_OPTIONS="${REINSTALL_OPTIONS} --certificates ${NETDATA_CERT_MODE}"
fi

if [ -n "${NETDATA_CERT_TEST_URL}" ]; then
  REINSTALL_OPTIONS="${REINSTALL_OPTIONS} --certificate-test-url ${NETDATA_CERT_TEST_URL}"
fi

# -----------------------------------------------------------------------------
progress "Attempt to create user/group netdata/netadata"

# These variables are consumed by helper functions from functions.sh.
# shellcheck disable=SC2034
NETDATA_WANTED_GROUPS="docker nginx varnish adm nsd proxy squid ceph nobody I2C"
# shellcheck disable=SC2034
NETDATA_ADDED_TO_GROUPS=""
# Default user/group
# shellcheck disable=SC2034
NETDATA_USER="netdata"
NETDATA_GROUP="netdata"

create_netdata_accounts

# -----------------------------------------------------------------------------
progress "Install logrotate configuration for netdata"

install_netdata_logrotate || run_failed "Cannot install logrotate file for netdata."

progress "Install journald configuration for netdata"

install_netdata_journald_conf || run_failed "Cannot install journald file for netdata."

# -----------------------------------------------------------------------------
progress "Telemetry configuration"

# Opt-out from telemetry program
if [ -n "${NETDATA_DISABLE_TELEMETRY}" ]; then
  run touch "${NETDATA_USER_CONFIG_DIR}/.opt-out-from-anonymous-statistics"
else
  printf "You can opt out from anonymous statistics via the --disable-telemetry option, or by creating an empty file %s \n\n" "${NETDATA_USER_CONFIG_DIR}/.opt-out-from-anonymous-statistics"
fi

# -----------------------------------------------------------------------------
progress "Install netdata at system init"

install_netdata_service || run_failed "Cannot install netdata init service."

set_netdata_updater_channel || run_failed "Cannot set netdata updater tool release channel to '${RELEASE_CHANNEL}'"

# -----------------------------------------------------------------------------
progress "Install (but not enable) netdata updater tool"
install_netdata_updater || run_failed "Cannot install netdata updater tool."

# -----------------------------------------------------------------------------
progress "creating quick links"

dir_should_be_link() {
  local p="${1}" t="${2}" d="${3}" old

  old="${PWD}"
  cd "${p}" || return 0

  if [ -e "${d}" ]; then
    if [ -h "${d}" ]; then
      run rm "${d}"
    else
      run mv -f "${d}" "${d}.old.$$"
    fi
  fi

  run ln -s "${t}" "${d}"
  cd "${old}" || true
}

dir_should_be_link . bin sbin
dir_should_be_link usr ../bin bin
dir_should_be_link usr ../bin sbin
dir_should_be_link usr . local

dir_should_be_link . etc/netdata netdata-configs
dir_should_be_link . usr/share/netdata/web netdata-web-files
dir_should_be_link . usr/libexec/netdata netdata-plugins
dir_should_be_link . var/lib/netdata netdata-dbs
dir_should_be_link . var/cache/netdata netdata-metrics
dir_should_be_link . var/log/netdata netdata-logs

dir_should_be_link etc/netdata ../../usr/lib/netdata/conf.d orig

# -----------------------------------------------------------------------------
progress "fix permissions"

run chmod g+rx,o+rx /opt
# Makeself creates implicit package parents with a private umask. Apply package
# permissions only to shipped paths, never to discovered application state.
if [ ! -s "${NETDATA_PREFIX}/system/package-manifest" ]; then
  run_failed "Missing package path inventory"
  exit 1
fi
while IFS= read -r package_path; do
  path="${NETDATA_PREFIX}/${package_path}"
  [ -e "${path}" ] || [ -L "${path}" ] || continue
  if [ -d "${path}" ] && [ ! -L "${path}" ]; then
    run chmod go+rx "${path}" || exit 1
    # Only shipped executable directories belong to this permission migration.
    # Do not discover descendants or change plugin files and application state.
    case "${package_path}" in
      . | ./bin | ./bin/* | ./usr | ./usr/libexec | ./usr/libexec/* | ./system | ./system/*)
        run chmod go-w "${path}" || exit 1 ;;
    esac
  fi
  case "${package_path}" in
    ./usr/libexec/netdata/plugins.d/ebpf.d | ./usr/libexec/netdata/plugins.d/ebpf.d/*)
      run chown -h "root:${NETDATA_GROUP}" "${path}" || exit 1 ;;
  esac
done < "${NETDATA_PREFIX}/system/package-manifest"

install_netdata_dirs

# Earlier static packages leaked the builder's otel-plugin state into the
# archive; extracting it left root-owned parent directories under
# var/log/netdata/otel, which the otel-plugin (running as netdata) cannot
# write to, crash-looping the plugin. Repair ownership on every
# install/update so affected installs self-heal. The daemon only chowns
# the log dir non-recursively, so nothing else fixes the subtree.
if [ -d "${NETDATA_LOG_DIR}/otel" ]; then
  run chown -R ${NETDATA_USER}:${NETDATA_GROUP} "${NETDATA_LOG_DIR}/otel"
fi

# The Go helper replaces the old Bash artifact. Remove leftovers from an
# overlay upgrade so persisted defaults cannot keep executing stale code.
if [ -e "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/cgroup-name.sh" ] ||
  [ -L "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/cgroup-name.sh" ]; then
  run rm -f "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/cgroup-name.sh"
fi

# The analytics script is no longer shipped; an overlay upgrade would keep it.
run rm -f "${NETDATA_PREFIX}/usr/libexec/netdata/plugins.d/anonymous-statistics.sh"

# The otel-signal-viewer plugin was removed in favour of otel-plugin. Native
# packages drop its files via Obsoletes/Replaces, but an overlay upgrade only
# stops shipping them, so both artifacts linger here. Only stock paths are
# touched, never user config.
for x in usr/libexec/netdata/plugins.d/otel-signal-viewer-plugin \
  usr/lib/netdata/conf.d/otel-signal-viewer.yaml; do
  if [ -e "${NETDATA_PREFIX}/${x}" ] || [ -L "${NETDATA_PREFIX}/${x}" ]; then
    run rm -f "${NETDATA_PREFIX}/${x}"
  fi
done

# -----------------------------------------------------------------------------

progress "changing plugins ownership and permissions"

for x in ndsudo apps.plugin perf.plugin slabinfo.plugin debugfs.plugin freeipmi.plugin ipmi.plugin wmi.plugin ha.plugin cgroup-network local-listeners network-viewer.plugin ebpf.plugin ebpf-go.plugin nfacct.plugin xenstat.plugin python.d.plugin charts.d.plugin go.d.plugin scripts.d.plugin dem.plugin snmp-trap-profile-gen cgroup-network-helper.sh cgroup-name otel-plugin otelcol.plugin systemd-journal.plugin macos-logs.plugin netflow-plugin; do
  f="usr/libexec/netdata/plugins.d/${x}"
  if [ -f "${f}" ]; then
    run chown root:${NETDATA_GROUP} "${f}"
  fi
done

if [ -f "usr/libexec/netdata/plugins.d/apps-jvm-reader" ]; then
  run chown "root:${NETDATA_GROUP}" "usr/libexec/netdata/plugins.d/apps-jvm-reader" || exit 1
  run chmod 0750 "usr/libexec/netdata/plugins.d/apps-jvm-reader" || exit 1
fi

if [ -f "usr/libexec/netdata/plugins.d/netdata-otelcol" ]; then
  run chown "root:${NETDATA_GROUP}" "usr/libexec/netdata/plugins.d/netdata-otelcol" || exit 1
  run chmod 0750 "usr/libexec/netdata/plugins.d/netdata-otelcol" || exit 1
  if ! run setcap "cap_net_bind_service=p" "usr/libexec/netdata/plugins.d/netdata-otelcol"; then
    warning "Could not grant netdata-otelcol permission to bind privileged ports."
  fi
fi

if command -v setcap >/dev/null 2>&1; then
  if [ -f "usr/libexec/netdata/plugins.d/apps.plugin" ]; then
    if ! run setcap "cap_dac_read_search,cap_sys_ptrace=ep" "usr/libexec/netdata/plugins.d/apps.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/apps.plugin"
    fi
  fi
  if [ -f "usr/libexec/netdata/plugins.d/slabinfo.plugin" ]; then
    if ! run setcap "cap_dac_read_search=ep" "usr/libexec/netdata/plugins.d/slabinfo.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/slabinfo.plugin"
    fi
  fi
  if [ -f "usr/libexec/netdata/plugins.d/debugfs.plugin" ]; then
    if ! run setcap "cap_dac_read_search,cap_audit_control=ep" "usr/libexec/netdata/plugins.d/debugfs.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/debugfs.plugin"
    fi
  fi
  if [ -f "usr/libexec/netdata/plugins.d/go.d.plugin" ]; then
    if ! run setcap "cap_dac_read_search+epi cap_net_admin+epi cap_net_raw=eip cap_net_bind_service=eip" "usr/libexec/netdata/plugins.d/go.d.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/go.d.plugin"
    fi
  fi
  # CAP_NET_RAW lets wmi.plugin ping the monitored hosts. There is deliberately
  # no setuid fallback: without the capability the plugin skips ping.
  if [ -f "usr/libexec/netdata/plugins.d/wmi.plugin" ]; then
    if ! run setcap "cap_net_raw=ep" "usr/libexec/netdata/plugins.d/wmi.plugin"; then
      warning "wmi.plugin did not get the CAP_NET_RAW capability, so it cannot ping the Windows hosts it monitors."
    fi
  fi

  perf_caps="cap_sys_admin=ep"
  if command -v capsh >/dev/null 2>&1 && capsh --supports=cap_perfmon 2>/dev/null; then
    perf_caps="cap_perfmon=ep"
  fi

  if [ -f "usr/libexec/netdata/plugins.d/perf.plugin" ]; then
    if ! run setcap "${perf_caps}" "usr/libexec/netdata/plugins.d/perf.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/perf.plugin"
    fi
  fi
  if [ -f "usr/libexec/netdata/plugins.d/systemd-journal.plugin" ]; then
    if ! run setcap "cap_dac_read_search=eip" "usr/libexec/netdata/plugins.d/systemd-journal.plugin"; then
      run chmod 4750 "usr/libexec/netdata/plugins.d/systemd-journal.plugin"
    fi
  fi
  if [ -f "usr/libexec/netdata/plugins.d/macos-logs.plugin" ]; then
    run chmod 4750 "usr/libexec/netdata/plugins.d/macos-logs.plugin"
  fi
else
  if [ -f "usr/libexec/netdata/plugins.d/wmi.plugin" ]; then
    warning "setcap is not available, so wmi.plugin cannot get the CAP_NET_RAW capability and cannot ping the Windows hosts it monitors."
  fi
  for x in apps.plugin perf.plugin slabinfo.plugin debugfs.plugin; do
    f="usr/libexec/netdata/plugins.d/${x}"
    if [ -f "${f}" ]; then
      run chmod 4750 "${f}"
    fi
  done
  if [ -f "usr/libexec/netdata/plugins.d/systemd-journal.plugin" ]; then
    run chmod 4750 "usr/libexec/netdata/plugins.d/systemd-journal.plugin"
  fi
  if [ -f "usr/libexec/netdata/plugins.d/macos-logs.plugin" ]; then
    run chmod 4750 "usr/libexec/netdata/plugins.d/macos-logs.plugin"
  fi
fi

for x in ndsudo freeipmi.plugin ipmi.plugin cgroup-network local-listeners network-viewer.plugin ebpf.plugin ebpf-go.plugin nfacct.plugin xenstat.plugin; do
  f="usr/libexec/netdata/plugins.d/${x}"

  if [ -f "${f}" ]; then
    run chmod 4750 "${f}"
  fi
done

for x in otel-plugin netflow-plugin snmp-trap-profile-gen cgroup-name wmi.plugin ha.plugin; do
  f="usr/libexec/netdata/plugins.d/${x}"
  if [ -f "${f}" ]; then
    run chmod 0750 "${f}"
  fi
done

# -----------------------------------------------------------------------------

replace_symlink() {
  target="${1}"
  name="${2}"
  rm -f "${name}"
  ln -s "${target}" "${name}"
}

ensure_ca_certificates_link() {
  local ssl_prefix="/opt/netdata/etc/ssl/"
  local link_path="${ssl_prefix}/certs/ca-certificates.crt"

  # If ca-certificates.crt already exists, we're done
  [ -e "${link_path}" ] && return 0

  local cert_names=(
    "certs/ca-bundle.crt" # RHEL, Fedora, RHEL clones
    "ca-bundle.pem"       # SLE, OpenSUSE
    "cert.pem"            # Alpine
  )

  mkdir -p "$(dirname "${link_path}")"

  for cert_name in "${cert_names[@]}"; do
    local target="${ssl_prefix}/${cert_name}"

    if [ -f "${target}" ] && [ -r "${target}" ]; then
      # Create relative symlink to avoid breaking if Netdata is uninstalled
      if command -v realpath >/dev/null 2>&1; then
        ln -s "$(realpath --relative-to="$(dirname "${link_path}")" "${target}")" "${link_path}"
      else
        ln -s "../${cert_name}" "${link_path}"
      fi
      return 0
    fi
  done

  echo "Warning: No valid certificate bundle found"
  return 1
}

select_system_certs() {
  if [ -d /etc/pki/tls ]; then
    echo "${1} /etc/pki/tls for TLS configuration and certificates"
    replace_symlink /etc/pki/tls /opt/netdata/etc/ssl
  elif [ -d /etc/ssl ]; then
    echo "${1} /etc/ssl for TLS configuration and certificates"
    replace_symlink /etc/ssl /opt/netdata/etc/ssl
  fi

  # Ensure static curl can find the certificates
  ensure_ca_certificates_link
}

select_internal_certs() {
  echo "Using bundled TLS configuration and certificates"
  replace_symlink /opt/netdata/share/ssl /opt/netdata/etc/ssl
}

certs_selected() {
  [ -L /opt/netdata/etc/ssl ] || return 1
}

test_certs() {
  /opt/netdata/bin/curl --fail --max-time 300 --silent --output /dev/null "${NETDATA_CERT_TEST_URL}"

  case "$?" in
    35 | 77)
      echo "Failed to load certificate files for test."
      return 1
      ;;
    60 | 82 | 83)
      echo "Certificates cannot be used to connect to ${NETDATA_CERT_TEST_URL}"
      return 1
      ;;
    53 | 54 | 66)
      echo "Unable to use OpenSSL configuration associated with certificates"
      return 1
      ;;
    0) echo "Successfully connected to ${NETDATA_CERT_TEST_URL} using certificates" ;;
    *) echo "Unable to test certificates due to networking problems, blindly assuming they work" ;;
  esac
}

# If the user has manually set up certificates, don’t mess with it.
if [ ! -L /opt/netdata/etc/ssl ] && [ -d /opt/netdata/etc/ssl ]; then
  echo "Preserving existing user configuration for TLS"
else
  echo "Configure TLS certificate paths (mode: ${NETDATA_CERT_MODE})"
  case "${NETDATA_CERT_MODE}" in
    check)
      select_system_certs "Testing"
      if certs_selected && test_certs; then
        select_system_certs "Using"
      else
        select_internal_certs
      fi
      ;;
    bundled) select_internal_certs ;;
    *)
      select_system_certs "Using"
      if ! certs_selected; then
        select_internal_certs
      fi
      ;;
  esac
fi

# -----------------------------------------------------------------------------

echo "Save install options"
grep -qv 'IS_NETDATA_STATIC_BINARY="yes"' "${NETDATA_PREFIX}/etc/netdata/.environment" || echo IS_NETDATA_STATIC_BINARY=\"yes\" >>"${NETDATA_PREFIX}/etc/netdata/.environment"
REINSTALL_OPTIONS="$(echo "${REINSTALL_OPTIONS}" | awk '{gsub("/", "\\/"); print}')"
sed -i "s/REINSTALL_OPTIONS=\".*\"/REINSTALL_OPTIONS=\"${REINSTALL_OPTIONS}\"/" "${NETDATA_PREFIX}/etc/netdata/.environment"

# -----------------------------------------------------------------------------
if [ ${STARTIT} -eq 0 ]; then
  create_netdata_conf "${NETDATA_PREFIX}/etc/netdata/netdata.conf"
  netdata_banner "is installed now!"
else
  progress "starting netdata"

  if restart_netdata "${NETDATA_PREFIX}/bin/netdata"; then
    create_netdata_conf "${NETDATA_PREFIX}/etc/netdata/netdata.conf" "http://localhost:19999/netdata.conf"
    netdata_banner "is installed and running now!"
  else
    static_start_status=$?
    create_netdata_conf "${NETDATA_PREFIX}/etc/netdata/netdata.conf"
    printf 'Netdata failed to start (status %s).\n' "$static_start_status" >&2
    exit "$static_start_status"
  fi
fi
run chmod 0644 "${NETDATA_PREFIX}/etc/netdata/netdata.conf"
