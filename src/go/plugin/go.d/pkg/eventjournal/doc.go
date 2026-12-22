// SPDX-License-Identifier: GPL-3.0-or-later

// Package eventjournal stores collector events in systemd-compatible journal files under the Netdata log directory
// and serves them through a Netdata logs Function.
//
// Layout: every consumer owns a namespace directory, and every owner inside it (normally a job, or a whole collector
// whose jobs share one stream) owns one stream:
//
//	<log dir>/<namespace>/<owner>/<machine-id>/<source>.journal
//
// The strict active filename shown here is used with OwnerRetention. Archived files use
// <source>@<seqnum-id>-<head-seqnum>-<head-realtime>.journal. MachineRetention also uses that pattern for active
// files. SNMP traps use MachineRetention to keep the shipped layout.
//
// The log directory is NETDATA_LOG_DIR, then the build-time log directory, then /var/log/netdata.
//
// Writing: one filesystem lease protects each dedicated owner directory across file rotation and machine-ID changes.
// OpenWriter acquires it before inspecting or opening the journal, and Close releases it after SDK shutdown.
// Call OpenWriter only during active ownership, after predecessor cleanup in a managed collector.
// Write enqueues and a single worker encodes and appends entries. The worker periodically syncs pending entries
// and enforces retention. Flush and Close explicitly sync pending entries. The first worker failure stops the
// stream and is reported once through WriterConfig.OnFailure. Every Close caller receives the same shutdown result.
//
// Sharing: the lease admits one writer per stream directory, also within one process. When several producers, such
// as every job of one collector, write one stream, a SharedWriter owned outside the jobs holds the Writer. It opens
// the stream on the first Write, or at process start through OpenExisting when the stream already exists so its
// retention keeps running, replaces the stream on the next Write after a failure, and closes it only on Close,
// normally from a plugin-shutdown hook. Producer starts and stops never open or close it.
//
// Reading: a LogsHandler answers the logs Function of one namespace. Each owner directory is a log source, so a
// stream stays browsable after its job stops. The journal SDK provides facets, histograms, filters and paging;
// LogsConfig adds forced-visible columns and compare pairs to the SDK's columns. Scan reads the entries of one stream
// that have given field values, for a consumer that evaluates its own history.
//
// Retention: RetentionConfig is the user-facing `retention` option block (max_size, max_duration, rotation_size,
// rotation_duration). Each consumer supplies its own positive default max_size. An omitted, null or empty max_size
// uses that default. OwnerRetention is the default storage mode. It counts files across machine IDs in one owner
// directory and uses the newest saved entry to determine a file's age. Implicit maintenance errors surface at
// startup, as worker failures on rotation, or in the result of Close. MachineRetention preserves the earlier
// machine-local SDK policy.
//
// Host identity: HostIdentity loads the machine and boot IDs written into journal headers. Its default state
// directory is shared by every consumer in the plugin process.
package eventjournal
