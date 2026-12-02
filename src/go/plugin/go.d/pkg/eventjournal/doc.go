// SPDX-License-Identifier: GPL-3.0-or-later

// Package eventjournal stores collector events in systemd-compatible journal files under the Netdata log directory
// and serves them through a Netdata logs Function.
//
// Layout: every consumer owns a namespace directory, and every owner inside it (normally a job) owns one stream:
//
//	<log dir>/<namespace>/<owner>/<machine-id>/<source>@<seqnum-id>-<head-seqnum>-<head-realtime>.journal
//
// The log directory is NETDATA_LOG_DIR, then the build-time log directory, then /var/log/netdata.
//
// Writing: a Writer owns one stream. Write only enqueues; a single worker goroutine encodes each entry through the
// consumer's Encoder, appends it, syncs pending entries to disk once per second (Flush and Close sync at once), and
// enforces the stream's retention policy on a schedule derived from it. The first worker error stops the stream
// permanently and is reported once through WriterConfig.OnFailure; later calls return that error.
//
// Reading: a LogsHandler answers the logs Function of one namespace. Each owner directory is a log source, so a
// stream stays browsable after its job stops. The journal SDK provides facets, histograms, filters and paging.
//
// Retention: RetentionConfig is the user-facing `retention` option block (max_size, max_duration, rotation_size,
// rotation_duration). Each consumer supplies its own positive default max_size; a null or empty max_size also means
// that default, so size-based eviction cannot be disabled.
//
// Host identity: HostIdentity loads the machine and boot IDs written into journal headers. Its default state
// directory is shared by every consumer in the plugin process.
package eventjournal
