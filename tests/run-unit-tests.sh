#!/usr/bin/env bash
#
# Copyright: 2020-2024 (c) Netdata Inc.
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Author: Austin S. Hemmelgarn <austin@netdata.cloud>
#
# shellcheck disable=SC2230

install_netdata() {
  echo "Installing Netdata"

  NETDATA_CMAKE_OPTIONS="-DCMAKE_BUILD_TYPE=Debug -DENABLE_ADDRESS_SANITIZER=On" \
  fakeroot ./netdata-installer.sh \
    --install-prefix "$HOME" \
    --dont-wait \
    --dont-start-it \
    --disable-lto
}

c_unit_tests() {
  echo "Running C code unit tests"

  ASAN_OPTIONS=detect_leaks=0 \
  "$HOME"/netdata/usr/sbin/netdata -W unittest || return 1

  # A process of its own: it re-initializes the process-wide dbengine page allocators.
  ASAN_OPTIONS=detect_leaks=0 \
  "$HOME"/netdata/usr/sbin/netdata -W counter-page-tests
}

system_info_unit_test() {
  echo "Running system-info shell tests"
  /bin/sh "$(dirname "$0")/system-info-test.sh"
}

system_info_windows_unit_test() {
  echo "Running Windows system-info source/stub tests"
  python3 "$(dirname "$0")/system-info-windows-test.py"
}

kickstart_path_unit_test() {
  echo "Running kickstart path shell tests"
  /bin/sh "$(dirname "$0")/kickstart-path-sanitizer-test.sh"
}

spawn_server_unit_tests() {
  # Shared with the macOS CI job, which builds netdata and then runs only this suite.
  bash "$(dirname "$0")/spawn-server-tests.sh"
}

acl_tests() {
  echo "Running ACL and bearer protection shell tests"
  # The build does not install developer test scripts, so render acl.sh from its
  # template against the install made above.
  acl_script="$(mktemp)" || return 1
  sed -e "s|@varlibdir_POST@|$HOME/netdata/var/lib/netdata|g" \
      -e "s|@sbindir_POST@|$HOME/netdata/usr/sbin|g" \
      "$(dirname "$0")/acls/acl.sh.in" > "$acl_script" || return 1
  if grep -q '@[A-Za-z_]*@' "$acl_script"; then
    echo "acl.sh.in has a placeholder this runner does not substitute" >&2
    return 1
  fi
  # acl.sh reads its netdata.cfg templates from the working directory
  (cd "$(dirname "$0")/acls" &&
    ASAN_OPTIONS=detect_leaks=0 \
    bash "$acl_script")
  rc=$?
  rm -f "$acl_script"
  return $rc
}

ndsudo_tests() {
  echo "Running ndsudo template binding tests"
  # ndsudo is built only with the Go or scripts plugin, which the install above skips when it
  # cannot get a Go toolchain, so build the helper on its own (it does not use libnetdata).
  ndsudo_src="$(dirname "$0")/../src/collectors/utils"
  ndsudo_dir="$(mktemp -d)" || return 1
  gcc -O1 -g -fsanitize=address -Wall -Wno-unused-result -I "$ndsudo_src" \
    -o "$ndsudo_dir/ndsudo" "$ndsudo_src/ndsudo.c" "$ndsudo_src/ndsudo-supervisor.c" || return 1
  # Needs root: while it runs it puts argv-printing stubs in /usr/local/bin for the tools the
  # runner lacks, and removes them on exit.
  sudo env ASAN_OPTIONS=detect_leaks=0 \
    bash "$(dirname "$0")/ndsudo-linux.sh" --install-stubs "$ndsudo_dir/ndsudo"
  rc=$?
  rm -rf "$ndsudo_dir"
  return $rc
}

install_netdata || exit 1

c_unit_tests || exit 1

system_info_unit_test || exit 1

system_info_windows_unit_test || exit 1

kickstart_path_unit_test || exit 1

spawn_server_unit_tests || exit 1

acl_tests || exit 1

ndsudo_tests || exit 1
