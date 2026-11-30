# Publishing Agent DEBs

The native packaging workflow chooses one build per distribution and version to supply every `*_all.deb`.
It prefers amd64 and otherwise uses the first architecture in the build matrix order. A suite requires that
build's tested artifact from the signing step before it can publish packages from any architecture.

Before either host receives a new shared file, the publisher reserves its SHA-256 on `packages2.netdata.cloud`.
This authority records one digest per distro, suite and filename across all release channels. The primary host
keeps a copy of the approved receipt. If SSH to the authority is unavailable, first publication fails. Rerun the
affected suite's publisher job after SSH access returns, using the original run's tested artifacts. During the
outage the primary can retry files covered by matching local receipts. A checksum conflict from the authority
stops publication.

For each repository and host, the publisher submits missing shared packages. It waits for APT to resolve each
exact version from the signed index, downloads the advertised URL, and checks its size and SHA-256. The served file must match the exact bytes saved
after the owner's signing step. The publisher checks both the destination hostname and the APT client URL
at `http://repository.netdata.cloud` before submitting the architecture-specific packages.
A failed check withholds the Agent at that destination. The workflow reports a failure on
`packages.netdata.cloud` as a warning and a failure on `packages2.netdata.cloud` as an error.

## Package host setup

Before the first release, confirm that the workflow's existing SSH identity for `netdatabot` can execute
the receipt helper via `sh -s` on both package hosts. Provision persistent storage writable by that account
at `/home/netdatabot/package-receipts`, alongside the incoming directory. The helper creates private
subdirectories and atomically claims each filename using a hard link on that filesystem. It requires GNU
coreutils. Preserve receipts across inbox cleanup. Restore the authoritative receipt store before resuming
publication after a host replacement.

For example, the receipt for a Debian Trixie package lives at
`/home/netdatabot/package-receipts/debian/trixie/<filename>.sha256`.
It records the submitted artifact digest even during the interval between upload and indexing.

## Retrying a release

Start this publication procedure with a new package version. After an interrupted upload or an indexing timeout,
rerun the affected suite's publisher job using the original run's tested artifacts, including for a primary-host
warning. A full workflow rerun also keeps the first tested archive for each architecture within that run.
An identical receipt permits the retry. If the receipt, signed index or downloaded bytes conflict with the build,
inspect the reported filename and digests.
Recover with the original artifacts or publish a new version. Keep the receipt and historical package in place.
