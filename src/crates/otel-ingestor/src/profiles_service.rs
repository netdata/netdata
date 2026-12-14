//! The OTLP profiles ingestion service: receives
//! `ExportProfilesServiceRequest`s and lands them in per-tenant WALs — the
//! profiles analog of [`crate::trace_service::NetdataTracesService`], with the
//! same transport-agnostic core ([`NetdataProfilesService::export_profiles`])
//! and the same three phases: prepare the frame lock-free
//! (`ng_flatten::prepare_profile_frame`: resolve the request dictionary, apply
//! the ingestion window, flatten, encode), write it under the tenant's writer
//! lock, then, without the lock and in a task of its own, wait for a sync
//! round that covers it and count the samples.
//!
//! ## Partitioning
//!
//! Profiles are **unpartitioned**, as traces are: every sample goes to the
//! logs-convention *unattributed* stream (`partition_key = 0`, `content_meta`
//! = the version-tagged empty `ServiceStream` blob). See
//! `trace_service.rs` for why that stream is the forward-compatible choice.
//!
//! ## Rejections
//!
//! A sample is dropped when its timestamp is outside
//! `[now - max_age, now + future_skew]`, when it carries no value, or when it
//! references a stack that the request dictionary does not have (see
//! `ng_flatten::flatten_profile_request`). OTLP reports rejections per
//! profile, and a profile here is kept or dropped sample by sample, so the
//! count goes into `partial_success.error_message` and `rejected_profiles`
//! stays zero. The RPC still succeeds, and the ack is returned only after the
//! WAL sync.

use std::sync::{Arc, Mutex};

use file_registry::{Identity, MonotonicClock, TenantId};
use opentelemetry_proto::tonic::collector::profiles::v1development::{
    ExportProfilesPartialSuccess, ExportProfilesServiceRequest, ExportProfilesServiceResponse,
    profiles_service_server::ProfilesService,
};
use tonic::{Request, Response, Status};

use crate::ledger_sender::LedgerSender;
use crate::tenant::extract_tenant_id;
use crate::tenant_writers::{
    TenantWriters, check_frame_size, export_task_ended, storage_unavailable,
};
use otel_bridge::config::AuthConfig;
use otel_bridge::signals::Signal;
use otel_derived_metrics::DerivedMetrics;
use otel_logs_identity::ServiceStream;

/// Total samples across a request's resource/scope profiles.
fn count_samples(req: &ExportProfilesServiceRequest) -> usize {
    req.resource_profiles
        .iter()
        .flat_map(|rp| rp.scope_profiles.iter())
        .flat_map(|sp| sp.profiles.iter())
        .map(|p| p.samples.len())
        .sum()
}

/// Build the OTLP `partial_success` payload from a request's rejected
/// samples. `None` only when nothing was rejected (full success).
fn build_partial_success(rejected: usize) -> Option<ExportProfilesPartialSuccess> {
    if rejected == 0 {
        return None;
    }
    Some(ExportProfilesPartialSuccess {
        rejected_profiles: 0,
        error_message: format!(
            "{} sample{} rejected: timestamp outside the ingestion window (older than \
             max_age, or more than future_skew ahead), no value, or an unknown stack",
            rejected,
            if rejected == 1 { "" } else { "s" },
        ),
    })
}

/// Transport-agnostic sink for OTLP profile exports: appends flattened frames
/// to per-tenant WALs and forwards lifecycle events to the ledger.
pub struct NetdataProfilesService {
    /// The per-tenant WAL writers of this signal.
    writers: TenantWriters,
    /// The process-wide monotonic clock shared by every signal (see
    /// `trace_service.rs`).
    clock: Arc<Mutex<MonotonicClock>>,
    /// Global ingestion time-bounds, applied per sample inside
    /// `prepare_profile_frame`.
    ingest_bounds: otel_bridge::config::IngestConfig,
    auth: AuthConfig,
    /// Charts the plugin derives from what it ingests (`otel-derived-metrics`).
    derived_metrics: Option<Arc<DerivedMetrics>>,
}

impl NetdataProfilesService {
    pub fn new(
        ledger_sender: Arc<LedgerSender>,
        wal_config: otel_bridge::config::WalConfig,
        ingest_bounds: otel_bridge::config::IngestConfig,
        seq_allocator: Arc<wal::SeqAllocator>,
        clock: Arc<Mutex<MonotonicClock>>,
        auth: AuthConfig,
        instance_identity: Identity,
    ) -> Self {
        Self {
            writers: TenantWriters::new(
                Signal::Profiles,
                ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT,
                wal_config,
                seq_allocator,
                instance_identity,
                ledger_sender,
            ),
            clock,
            ingest_bounds,
            auth,
            derived_metrics: None,
        }
    }

    /// Sets where export outcomes are recorded; only before the service is
    /// shared.
    pub(crate) fn set_derived_metrics(&mut self, derived_metrics: Arc<DerivedMetrics>) {
        self.derived_metrics = Some(derived_metrics);
    }

    /// The default (non-overridden) WAL rotation `max_duration`; see
    /// `NetdataTracesService::default_max_file_duration`.
    pub fn default_max_file_duration(&self) -> std::time::Duration {
        self.writers.default_max_file_duration()
    }

    /// Rotate any per-tenant WAL stream whose active file has passed a
    /// rotation threshold as of now (the idle-rotation sweep); see
    /// `NetdataTracesService::sweep_expired_rotations`.
    pub fn sweep_expired_rotations(&self) {
        let now_ns = self.clock.lock().unwrap().now_ns();
        self.writers.rotate_expired(now_ns);
    }

    /// The transport-agnostic OTLP profiles export core, shared by the gRPC
    /// wrapper and the OTLP/HTTP front end.
    pub(crate) async fn export_profiles(
        &self,
        tenant_id: &TenantId,
        request: ExportProfilesServiceRequest,
    ) -> Result<ExportProfilesServiceResponse, Status> {
        // Nothing to write — no clock tick, no writer creation, no empty frame.
        if count_samples(&request) == 0 {
            return Ok(ExportProfilesServiceResponse {
                partial_success: None,
            });
        }

        // Phase 1 — prepare the frame WITHOUT holding any writer lock. The
        // clock tick is the base for server-stamped timestamps AND the
        // reference "now" for the ingestion window.
        let fallback_base_ns = self.clock.lock().unwrap().now_ns().as_u64();
        let bounds = ng_flatten::TimeBounds {
            min_ns: fallback_base_ns.saturating_sub(self.ingest_bounds.max_age_ns()),
            max_ns: fallback_base_ns.saturating_add(self.ingest_bounds.future_skew_ns()),
        };
        let frame = ng_flatten::prepare_profile_frame(request, fallback_base_ns, Some(bounds))
            .map_err(|e| {
                tracing::error!(%e, "failed to encode flattened profile frame");
                Status::internal("flatten encode error")
            })?;
        check_frame_size(frame.records, "samples", frame.data.len())?;
        let (kept, rejected) = (frame.records, frame.rejected);

        if rejected > 0 {
            tracing::warn!(
                tenant = %tenant_id,
                rejected,
                "rejected {} profile samples at ingest",
                rejected,
            );
        }
        if kept == 0 {
            return Ok(counted_response(
                self.derived_metrics.as_deref(),
                0,
                rejected,
            ));
        }

        // Phase 2 — the write, under THIS TENANT's writer lock only. All sync
        // code: no `.await` while the guard is held.
        let tenant_writer = self.writers.writer_for(tenant_id).map_err(|e| {
            tracing::error!(%e, tenant = %tenant_id, "failed to create profiles WAL writer");
            count_failed(self.derived_metrics.as_deref(), kept);
            storage_unavailable("WAL writer creation failed")
        })?;
        let unattributed = ServiceStream::new("", "");
        let content_meta = otel_logs_identity::encode_content_meta(&unattributed)
            .expect("the empty identity always encodes (version byte + two zero lengths)");
        let mark = {
            let mut writer = tenant_writer.lock();
            let ingestion_ns = self.clock.lock().unwrap().now_ns();
            writer
                .write_frame(
                    otel_logs_identity::partition_key(&unattributed),
                    &content_meta,
                    &frame.data,
                    wal::FrameMeta {
                        entry_count: frame.records,
                        ingestion_ns,
                        // Always Some here: the frame holds at least one sample.
                        log_ts_range: frame.ts_range.map(|(min, max)| {
                            (
                                file_registry::TimestampNs(min),
                                file_registry::TimestampNs(max),
                            )
                        }),
                    },
                )
                .map_err(|e| {
                    tracing::error!(%e, "failed to write profiles WAL frame");
                    count_failed(self.derived_metrics.as_deref(), kept);
                    storage_unavailable("WAL write error")
                })?;
            writer.write_mark()
        };

        // Written: the frame need not stay in memory while the request waits.
        drop(frame);

        // Phase 3 — wait for a sync round that covers the frame, in a task of
        // its own: a client that goes away drops this request, and the samples
        // it stored must still be synced, announced to the ledger and counted.
        let derived_metrics = self.derived_metrics.clone();
        let stored = tokio::spawn(async move {
            tenant_writer.make_durable(mark).await.map_err(|e| {
                tracing::error!(%e, "failed to sync profiles WAL");
                count_failed(derived_metrics.as_deref(), kept);
                storage_unavailable("WAL sync error")
            })?;
            Ok(counted_response(derived_metrics.as_deref(), kept, rejected))
        });

        stored.await.map_err(|e| export_task_ended(e, "profiles"))?
    }
}

/// Count the `kept` samples of an export that could not be stored: its answer
/// is [`storage_unavailable`], and the sender sends them again.
fn count_failed(derived_metrics: Option<&DerivedMetrics>, kept: usize) {
    if let Some(derived_metrics) = derived_metrics {
        derived_metrics.record_ingest_failed(Signal::Profiles, kept as u64);
    }
}

/// The response of a successful export that carried samples, counted for
/// self-monitoring on the way out.
fn counted_response(
    derived_metrics: Option<&DerivedMetrics>,
    kept: usize,
    rejected: usize,
) -> ExportProfilesServiceResponse {
    if let Some(derived_metrics) = derived_metrics {
        derived_metrics.record_ingest(Signal::Profiles, kept as u64, rejected as u64);
    }
    ExportProfilesServiceResponse {
        partial_success: build_partial_success(rejected),
    }
}

#[tonic::async_trait]
impl ProfilesService for NetdataProfilesService {
    /// gRPC entry point: resolve the tenant from request metadata, then run
    /// the transport-agnostic core both front ends share.
    #[tracing::instrument(skip_all)]
    async fn export(
        &self,
        request: Request<ExportProfilesServiceRequest>,
    ) -> Result<Response<ExportProfilesServiceResponse>, Status> {
        let tenant_id = extract_tenant_id(request.metadata(), &self.auth)?;
        let response = self
            .export_profiles(&tenant_id, request.into_inner())
            .await?;
        Ok(Response::new(response))
    }
}

#[cfg(test)]
pub(crate) mod tests {
    use std::collections::HashMap;

    use super::*;
    use file_registry::{InstanceId, MachineId};
    use opentelemetry_proto::tonic::profiles::v1development::{
        Function, Line, Location, Profile, ProfilesDictionary, ResourceProfiles, Sample,
        ScopeProfiles, Stack, ValueType,
    };

    /// A request of `n` samples on one two-frame stack (`work` called by
    /// `main`), one per timestamp from `base`, 1µs apart.
    pub(crate) fn samples_req(n: usize, base: u64) -> ExportProfilesServiceRequest {
        let function = |name_strindex| Function {
            name_strindex,
            ..Default::default()
        };
        let location = |function_index| Location {
            lines: vec![Line {
                function_index,
                ..Default::default()
            }],
            ..Default::default()
        };
        let samples = (0..n as u64)
            .map(|i| Sample {
                stack_index: 1,
                timestamps_unix_nano: vec![base + i * 1_000],
                ..Default::default()
            })
            .collect();
        ExportProfilesServiceRequest {
            resource_profiles: vec![ResourceProfiles {
                scope_profiles: vec![ScopeProfiles {
                    profiles: vec![Profile {
                        sample_type: Some(ValueType {
                            type_strindex: 1,
                            unit_strindex: 2,
                        }),
                        samples,
                        time_unix_nano: base,
                        ..Default::default()
                    }],
                    ..Default::default()
                }],
                ..Default::default()
            }],
            dictionary: Some(ProfilesDictionary {
                string_table: ["", "samples", "count", "main", "work"]
                    .iter()
                    .map(|s| s.to_string())
                    .collect(),
                function_table: vec![Function::default(), function(3), function(4)],
                location_table: vec![Location::default(), location(1), location(2)],
                stack_table: vec![
                    Stack::default(),
                    Stack {
                        location_indices: vec![2, 1],
                    },
                ],
                ..Default::default()
            }),
        }
    }

    fn test_service(wal_dir: std::path::PathBuf, max_age_secs: u64) -> NetdataProfilesService {
        let socket = format!(
            "/tmp/netdata-profiles-ingestor-test-{}.sock",
            std::process::id()
        );
        let sender = Arc::new(LedgerSender::new(
            &socket,
            Arc::default(),
            tokio_util::sync::CancellationToken::new(),
        ));
        let mut rotation = HashMap::new();
        rotation.insert(
            "default".to_string(),
            otel_bridge::config::RotationEntry {
                max_file_size: Some(bytesize::ByteSize::mb(64)),
                max_entries: Some(100_000),
                max_file_duration: Some(std::time::Duration::from_secs(3600)),
            },
        );
        let wal_config = otel_bridge::config::WalConfig {
            dir: wal_dir,
            crc_enabled: true,
            compression_enabled: true,
            rotation: otel_bridge::config::RotationPolicy::try_from(rotation)
                .expect("test rotation has a complete default"),
        };
        NetdataProfilesService::new(
            sender,
            wal_config,
            otel_bridge::config::IngestConfig {
                max_age: std::time::Duration::from_secs(max_age_secs),
                future_skew: std::time::Duration::from_secs(u64::MAX),
            },
            Arc::new(wal::SeqAllocator::ephemeral(0)),
            Arc::new(Mutex::new(MonotonicClock::new())),
            otel_bridge::config::AuthConfig::default(),
            Identity::new(
                MachineId::new(uuid::Uuid::from_u128(1)).unwrap(),
                InstanceId::new(uuid::Uuid::from_u128(2)).unwrap(),
            ),
        )
    }

    fn wal_files(dir: &std::path::Path) -> Vec<std::path::PathBuf> {
        let mut out = Vec::new();
        let mut stack = vec![dir.to_path_buf()];
        while let Some(d) = stack.pop() {
            for entry in std::fs::read_dir(&d).unwrap() {
                let p = entry.unwrap().path();
                if p.is_dir() {
                    stack.push(p);
                } else if p.extension().is_some_and(|e| e == "wal") {
                    out.push(p);
                }
            }
        }
        out
    }

    #[test]
    fn partial_success_shapes() {
        assert_eq!(build_partial_success(0), None);
        let one = build_partial_success(1).unwrap();
        assert_eq!(one.rejected_profiles, 0);
        assert!(one.error_message.starts_with("1 sample rejected"));
        assert!(
            build_partial_success(2)
                .unwrap()
                .error_message
                .starts_with("2 samples rejected")
        );
    }

    #[tokio::test]
    async fn export_writes_a_format4_frame_with_the_sample_time_range() {
        let tmp = tempfile::tempdir().unwrap();
        let service = test_service(tmp.path().to_path_buf(), u64::MAX);

        const T1: u64 = 1_700_000_000_000_000_000;
        let resp = service
            .export(Request::new(samples_req(2, T1)))
            .await
            .unwrap();
        assert!(resp.into_inner().partial_success.is_none());

        let writer = service
            .writers
            .existing(&TenantId::default_tenant())
            .unwrap();
        let events = writer.lock().shutdown_all().unwrap();
        assert!(
            events.iter().any(|e| matches!(
                e,
                wal::FileEvent::Closed {
                    entry_count,
                    min_timestamp_ns,
                    max_timestamp_ns,
                    ..
                } if *entry_count == 2
                    && min_timestamp_ns.0 == T1
                    && max_timestamp_ns.0 == T1 + 1_000
            )),
            "Closed must carry the sample time range: {events:?}"
        );

        let files = wal_files(tmp.path());
        assert_eq!(files.len(), 1);
        let mut reader = wal::Reader::open(&files[0]).unwrap();
        assert_eq!(
            reader.header().payload_format,
            ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT
        );
        assert_eq!(
            otel_logs_identity::decode_content_meta(&reader.header().content_meta),
            Some(ServiceStream::new("", "")),
        );
        let frame = reader.next_frame().unwrap().expect("one frame");
        let decoded =
            ng_flatten::decode_profile_frame(frame.data, ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT)
                .unwrap();
        assert_eq!(decoded.resources[0].scopes[0].samples.len(), 2);
        assert_eq!(decoded.stacks.stacks.len(), 1);
    }

    #[tokio::test]
    async fn empty_request_writes_nothing() {
        let tmp = tempfile::tempdir().unwrap();
        let service = test_service(tmp.path().to_path_buf(), u64::MAX);
        let resp = service
            .export_profiles(&TenantId::default_tenant(), samples_req(0, 1))
            .await
            .unwrap();
        assert!(resp.partial_success.is_none());
        assert!(wal_files(tmp.path()).is_empty());
    }

    #[tokio::test]
    async fn out_of_window_samples_are_reported_and_not_written() {
        let tmp = tempfile::tempdir().unwrap();
        // A one-hour window: samples stamped in 2023 are far outside it.
        let service = test_service(tmp.path().to_path_buf(), 3600);
        let resp = service
            .export_profiles(
                &TenantId::default_tenant(),
                samples_req(3, 1_700_000_000_000_000_000),
            )
            .await
            .unwrap();
        let partial = resp.partial_success.expect("rejections are reported");
        assert!(partial.error_message.starts_with("3 samples rejected"));
        assert!(wal_files(tmp.path()).is_empty());
    }
}
