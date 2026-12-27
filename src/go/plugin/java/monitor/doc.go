// SPDX-License-Identifier: GPL-3.0-or-later

// Package monitor implements nd-java-monitor, the root helper that java.plugin
// runs through ndsudo to discover JVMs and to load the OpenTelemetry Java agent
// into one of them.
//
// Root never contacts a JVM. To load the agent, the helper starts itself again
// as an unprivileged worker with the identity of the application. The worker
// becomes the Attach client, which asks its supervisor for a grant before
// contacting the JVM and again before loading.
package monitor
