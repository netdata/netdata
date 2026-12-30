// SPDX-License-Identifier: GPL-3.0-or-later

// Package monitor implements nd-java-monitor, the root helper that java.plugin
// runs through ndsudo. It loads the OpenTelemetry Java agent into one JVM, or checks
// whether that would work, or whether the application of a JVM can start with the launch
// option of Netdata.
//
// Root never contacts a JVM. The helper starts itself again as an unprivileged
// worker with the identity of the application. The worker becomes the Java client.
// For a load, the client asks its supervisor for a grant before contacting the JVM
// and again before loading. For a check, it only reads files.
package monitor
