#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Removes the Java bundle in the directory of this script. The uninstaller runs it, and the installer when
# the new build has no java.plugin. Applications must be able to start at every moment of the removal. This script
# removes itself last, so that the next run can finish an interrupted removal.

java="$(cd "$(dirname "$0")" && pwd)" || exit 1
launcher="${java}/netdata-java-start.jar"
script="${java}/remove.sh"

# Services and the documented shell command need this file. Without it, they start Java without the launch option.
rm -f "${java}/start.env" || exit 1
for file in "${java}"/* "${java}"/.[!.]*; do
  [ "${file}" = "${launcher}" ] || [ "${file}" = "${script}" ] || rm -rf "${file}"
done

# A JVM with the option does not start without the launcher. A process with the option in its environment
# passes it on to each JVM that it starts. A service or a shell may have read the file just before its removal.
sleep 2
keep_launcher() {
  # Only root can see the environment of all processes.
  [ -r /proc/1/environ ] || return 0
  for process in /proc/[0-9]*; do
    # Without the brackets, grep would find itself.
    grep -qs '[-]javaagent:.*netdata-java-start\.jar' "${process}/environ" "${process}/cmdline" && return 0
  done
  return 1
}
if keep_launcher; then
  echo >&2 "Kept ${launcher}."
  echo >&2 "Processes with the launch option of Netdata cannot start a JVM without it."
  echo >&2 "Remove the option from their services, restart them and delete the file. Services with the option:"
  echo >&2 "  ls /etc/systemd/system/*.d/netdata-java.conf"
  echo >&2 "Start scripts can have it, too."
  rm -f "${script}"
  exit 0
fi
rm -f "${launcher}"
rm -f "${script}"
rmdir "${java}"
