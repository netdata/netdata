#!/bin/sh

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)"

export DISABLE_TELEMETRY=1

agent_rpms() {
  # Minimal RPM images may not have find before package installation.
  for package in /netdata/artifacts/netdata*.rpm; do
    case "$package" in /netdata/artifacts/netdata-dem-runtime-*) continue ;; esac
    [ -f "$package" ] || continue
    printf '%s\n' "$package"
  done
}

install_debian_like() {
  # This is needed to ensure package installs don't prompt for any user input.
  export DEBIAN_FRONTEND=noninteractive

  if apt-cache show netcat 2>&1 | grep -q "No packages found"; then
    netcat="netcat-traditional"
  else
    netcat="netcat"
  fi

  apt-get update

  # Install Netdata
  # Strange quoting is required here so that glob matching works.
  # shellcheck disable=SC2046
  apt-get install -y $(find /netdata/artifacts -type f -name 'netdata*.deb' \
! -name '*dbgsym*' ! -name '*cups*' ! -name '*freeipmi*' ! -name 'netdata-dem-runtime_*') || exit 3

  # Install testing tools
  apt-get install -y --no-install-recommends curl dpkg-dev "${netcat}" jq || exit 1

  dpkg-architecture --equal amd64 || NETDATA_SKIP_EBPF=1
}

install_fedora_like() {
  # Using a glob pattern here because I can't reliably determine what the
  # resulting package name will be (TODO: There must be a better way!)

  PKGMGR="$( (command -v dnf > /dev/null && echo "dnf") || echo "yum")"

  if [ "${PKGMGR}" = "dnf" ]; then
    opts="--allowerasing"
  fi

  # Install Netdata
  # Strange quoting is required here so that glob matching works.
  # shellcheck disable=SC2046
  "${PKGMGR}" install -y $(agent_rpms) || exit 1

  # Install testing tools
  "${PKGMGR}" install -y curl nc jq || exit 1

  [ "$(rpm --eval '%{_build_arch}')" = "x86_64" ] || NETDATA_SKIP_EBPF=1
}

install_centos() {
  # Using a glob pattern here because I can't reliably determine what the
  # resulting package name will be (TODO: There must be a better way!)

  PKGMGR="$( (command -v dnf > /dev/null && echo "dnf") || echo "yum")"

  if [ "${PKGMGR}" = "dnf" ]; then
    opts="--allowerasing"
  fi

  # Install EPEL (needed for `jq`
  "${PKGMGR}" install -y epel-release || exit 1

  # Install Netdata
  # Strange quoting is required here so that glob matching works.
  # shellcheck disable=SC2046
  "${PKGMGR}" install -y $(agent_rpms) || exit 1

  # Install testing tools
  # shellcheck disable=SC2086
  "${PKGMGR}" install -y ${opts} curl nc jq || exit 1

  [ "$(rpm --eval '%{_build_arch}')" = "x86_64" ] || NETDATA_SKIP_EBPF=1
}

install_amazon_linux() {
  PKGMGR="$( (command -v dnf > /dev/null && echo "dnf") || echo "yum")"

  if [ "${PKGMGR}" = "dnf" ]; then
    opts="--allowerasing"
  fi

  # Install Netdata
  # Strange quoting is required here so that glob matching works.
  # shellcheck disable=SC2046
  "${PKGMGR}" install -y $(agent_rpms) || exit 1

  # Install testing tools
  # shellcheck disable=SC2086
  "${PKGMGR}" install -y ${opts} curl nc jq || exit 1

  [ "$(rpm --eval '%{_build_arch}')" = "x86_64" ] || NETDATA_SKIP_EBPF=1
}

install_suse_like() {
  # Using a glob pattern here because I can't reliably determine what the
  # resulting package name will be (TODO: There must be a better way!)

  # Install Netdata
  # Strange quoting is required here so that glob matching works.
  # shellcheck disable=SC2046
  zypper install -y --allow-downgrade --allow-unsigned-rpm $(agent_rpms) || exit 1

  # Install testing tools
  zypper install -y --allow-downgrade --no-recommends curl netcat-openbsd jq || exit 1

  [ "$(rpm --eval '%{_build_arch}')" = "x86_64" ] || NETDATA_SKIP_EBPF=1
}

dump_log() {
  cat ./netdata.log
}

check_package_owner() {
  case "${DISTRO}" in
    debian | ubuntu)
      owner=$(dpkg-query -S "$1") || exit 1
      owner=${owner%: *}
      ;;
    *) owner=$(rpm -qf --queryformat '%{NAME}\n' "$1") || exit 1 ;;
  esac
  if [ "${owner}" != "$2" ]; then
    printf "ERROR: expected %s to own %s, found %s\n" "$2" "$1" "${owner}" >&2
    exit 1
  fi
}

check_topology_ip_intel_stock() {
  stock_root="/usr/share/netdata/topology-ip-intel"

  for path in \
    "${stock_root}/README.md" \
    "${stock_root}/topology-ip-asn.mmdb" \
    "${stock_root}/topology-ip-geo.mmdb" \
    "${stock_root}/topology-ip-intel.json"
  do
    if [ ! -s "${path}" ]; then
      printf "ERROR: missing packaged topology IP intelligence payload file: %s\n" "${path}"
      exit 1
    fi
    check_package_owner "${path}" netdata-ip-intel-data
  done

  case "${DISTRO}" in
    debian | ubuntu) ;;
    *)
      license=$(rpm -q --queryformat '%{LICENSE}' netdata-ip-intel-data) || exit 1
      case "${license}" in
        *CC-BY-4.0*) ;;
        *) printf "ERROR: stock data RPM omits its CC-BY-4.0 license\n"; exit 1 ;;
      esac
      ;;
  esac

  if [ -e "${stock_root}/topology-ip-country.mmdb" ]; then
    printf "ERROR: obsolete packaged topology IP intelligence file still present: %s\n" \
      "${stock_root}/topology-ip-country.mmdb"
    exit 1
  fi
}

case "${DISTRO}" in
  debian | ubuntu)
    install_debian_like
    ;;
  fedora | oraclelinux)
    install_fedora_like
    ;;
  centos | centos-stream | rockylinux | almalinux)
    install_centos
    ;;
  amazonlinux)
    install_amazon_linux
    ;;
  opensuse)
    install_suse_like
    ;;
  *)
    printf "ERROR: unsupported distro: %s_%s\n" "${DISTRO}" "${DISTRO_VERSION}"
    exit 1
    ;;
esac

# These containers test ordinary Agent packages; runtime transactions require
# the dedicated live-systemd tests and explicit browser enrollment.
if [ -e /usr/lib/netdata/dem-runtime ]; then
  printf '%s\n' 'ERROR: generic package installation enrolled the optional DEM runtime' >&2
  exit 1
fi

echo "::group::Netdata buildinfo"
/usr/sbin/netdata -W buildinfo
echo "::endgroup::"

check_topology_ip_intel_stock
for path in /usr/libexec/netdata/plugins.d/otelcol.plugin /usr/libexec/netdata/plugins.d/netdata-otelcol \
            /usr/lib/netdata/conf.d/otelcol.conf /usr/lib/netdata/conf.d/otelcol/pipeline.conf \
            /etc/netdata/otelcol/pipelines; do
  check_package_owner "${path}" netdata-plugin-otelcol
done
for path in /usr/libexec/netdata/plugins.d/ha.plugin /usr/lib/netdata/conf.d/ha.conf \
            /usr/lib/netdata/conf.d/ha/group.conf; do
  check_package_owner "${path}" netdata-plugin-ha
done
check_package_owner /usr/lib/netdata/conf.d/health.d/ha.conf netdata
ha_plugin_mode=$(stat -c '%a %U:%G' /usr/libexec/netdata/plugins.d/ha.plugin) || exit 1
if [ "${ha_plugin_mode}" != "750 root:netdata" ]; then
  printf "ERROR: expected 750 root:netdata on ha.plugin, found %s\n" "${ha_plugin_mode}" >&2
  exit 1
fi

trap dump_log EXIT

export NETDATA_LIBEXEC_PREFIX=/usr/libexec/netdata
export NETDATA_SKIP_LIBEXEC_PARTS="freeipmi|xenstat|nfacct|cups"

if [ -n "${NETDATA_SKIP_EBPF}" ]; then
    export NETDATA_SKIP_LIBEXEC_PARTS="${NETDATA_SKIP_LIBEXEC_PARTS}|ebpf"
fi

/usr/sbin/netdata -D > ./netdata.log 2>&1 &

"${SCRIPT_DIR}/../../packaging/runtime-check.sh" || exit 1

trap - EXIT
