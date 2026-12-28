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
// The log directory is pluginconfig.LogDir.
//
// Writing: one filesystem lease protects each dedicated owner directory across file rotation and machine-ID changes.
// OpenWriter acquires it before inspecting or opening the journal, and Close releases it after SDK shutdown.
// Call OpenWriter only during active ownership, after predecessor cleanup in a managed collector.
// Write enqueues and a single worker encodes and appends entries. The worker periodically syncs pending entries
// and enforces retention. Flush and Close explicitly sync pending entries. The first worker failure stops the
// stream. WriterConfig.OnFailure reports discarded and unconfirmed entries once, split into primary and auxiliary
// records. A successful archive sync confirms its entries even if creating or syncing the successor fails. Every
// Close caller receives the same shutdown result. With UniqueOwnerRealtime, a sync also checkpoints the cursor
// before a later append can damage the header that backs it.
//
// Full disk: the journal SDK reserves space before an append changes the file, so a full disk is a worker failure like
// any other and leaves a file that the next writer can use. On file systems that write to new blocks each time, such as
// Btrfs, the reservation can be too small. The failure is then sdkjournal.ErrWriterFailed, and the file is treated as
// described next. IsStorageFailure recognizes both. A writer does not start again by itself: use a SharedWriter, or
// open a new Writer after a while.
//
// A rotation that finds no space deletes the files that exceed the retention limits and tries once more. With
// UniqueOwnerRealtime, a rotation applies max_size and max_duration only once the new file exists, so it stops the
// stream until there is space.
//
// Damaged files: a killed process or a failed writer can leave an active file with an incomplete append. The next open
// verifies each readable active file, which takes about a second for 200 MB. If its content is damaged, the open
// logs a warning and sets the file aside. Some rows of a damaged file can be missing.
// Nothing repairs the file:
//   - OwnerRetention renames it to damaged-<name>.<number>, which takes it out of the stream. This also applies to an
//     archived file with a damaged header. Only the newest such file is kept, for max_duration but at most 7 days. It
//     takes disk space beyond max_size: one file for each stream. A file without any content is deleted at once.
//     Recovery reads only through the tail sequence number of a retained file on the same machine. A read
//     error defers the open so a failed replacement cannot cause sequence numbers to be reused.
//   - MachineRetention renames it to <name>@<time>-<number>.journal~, as journald does. Queries still read it. It
//     counts in max_size, and retention deletes it before the other files. Recovery includes its tail sequence
//     number on later attempts and archives any older active file that would reuse those numbers.
//
// Verification errors other than proven damage leave the file in place. With MachineRetention, open checks
// the journal headers and, for size retention, the final object headers. An I/O error stops the open before
// the SDK can select an append target or prune history. IsStorageFailure includes Windows sharing conflicts.
//
// Sharing: the lease admits one writer per stream directory, also within one process. When several producers, such
// as every job of one collector, write one stream, a SharedWriter owned outside the jobs holds the Writer. It opens
// the stream on the first Write, or at process start through OpenExisting when the stream already exists so its
// retention keeps running, replaces the stream on the next Write after a failure, and closes it only on Close,
// normally from a plugin-shutdown hook. Producer starts and stops never open or close it. When the stream cannot be
// opened, for example on a full disk, or fails again right after a reopen, the first Write after a 10-second wait
// tries again. A single producer that needs to resume recording can own a SharedWriter, too, and Open it at its
// start.
//
// Per-job history: create one JobStore per namespace and register it as a
// process service. Record grants a single producer access to one job. Release
// drains and closes its writer. Retained jobs remain discoverable through
// Streams, with no worker or open journal between maintenance passes. Run
// checks job directories at startup and hourly, using the job's saved limits.
// A busy stream is skipped until the next pass. Only the timestamps of
// immutable archives are cached between passes. An unowned directory is
// removed only after its files have expired.
// Without Run, the store can discover streams for read-only scans, but cannot
// confirm a paging cursor.
//
// Reading: a LogsHandler answers the logs Function of one namespace. Each owner directory is a log source, so a
// stream stays browsable after its job stops. The journal SDK provides facets, histograms, filters and paging;
// LogsConfig adds forced-visible columns and compare pairs to the SDK's columns. Scan reads the entries of one stream
// that have given field values, for a consumer that evaluates its own history. The SDK maps the files it reads. If
// the disk cannot read one meanwhile, the query answers with status 503.
//
// Retention: RetentionConfig is the user-facing `retention` option block (max_size, max_duration, rotation_size,
// rotation_duration). Each consumer supplies its own positive default max_size. An omitted, null or empty max_size
// uses that default. OwnerRetention is the default storage mode. It counts files across machine IDs in one owner
// directory and uses the newest saved entry to determine a file's age. Implicit maintenance errors surface at
// startup, as worker failures on rotation, or in the result of Close. MachineRetention preserves the earlier
// machine-local SDK policy.
// RetireEmptyStream removes a closed owner-retention stream after its journal files have expired.
// Keep new writer opens excluded until it returns, including removal of the released lease file.
//
// Files in use: queries map the files they read, and Windows can refuse to delete a mapped file. Retention then renames
// the file to deleted-<name>.<number>, which takes it out of the stream. An active writer deletes it within about a
// minute after the last program closes it. A closed job retries on the next maintenance pass or open.
// Until then it takes disk space beyond max_size: one file for
// each running query. A file that stays in use for ten minutes is logged, at most once an hour for each stream.
//
// A program that opens a file without delete sharing blocks the rename, too. Such an archived file stays in the stream,
// and the SDK deletes no newer files until a later sweep can delete it; with MachineRetention the stream cannot be opened
// meanwhile. With OwnerRetention, whose rotation renames the active file, holding the active file stops the stream.
//
// Host identity: HostIdentity loads the machine and boot IDs written into journal headers. Its default state
// directory is shared by every consumer in the plugin process.
package eventjournal
