//! Fixtures for the profiles rpc test suite (`handler/tests.rs`): OTLP
//! profiles request builders (with span links and with source files and
//! line numbers when asked) and REAL
//! profile-WAL bytes (OTLP → the
//! production `ng_flatten::prepare_profile_frame` recipe), installed into
//! registries as a sealed SFST (written by the production range indexing)
//! or as an active synced WAL. The registries and file ids are the traces
//! fixtures' (`rpc/traces/fixtures.rs`). Test-only (`#[cfg(test)]` at the
//! module decl).

use std::sync::Arc;

use file_registry::{ByteSize, MonotonicClock, TenantId, TimestampNs};
use opentelemetry_proto::tonic::collector::profiles::v1development::ExportProfilesServiceRequest;
use opentelemetry_proto::tonic::common::v1::{AnyValue, KeyValue, any_value::Value as Av};
use opentelemetry_proto::tonic::profiles::v1development::{
    Function, KeyValueAndUnit, Line, Link, Location, Profile, ProfilesDictionary, ResourceProfiles,
    Sample, ScopeProfiles, Stack, ValueType,
};
use opentelemetry_proto::tonic::resource::v1::Resource;
use tokio::sync::RwLock;

use file_lifecycle::registry::TenantRegistries;

use crate::ledger::rpc::traces::fixtures::test_file_id;

/// One OTLP request: `service`'s profile of `sample_type` in `unit`.
/// `frames` are `(function, runtime)` pairs, `stacks` list each stack's
/// frame positions leaf first, and `samples` are `(unix seconds, value,
/// stack)`; all 0-based here and shifted past the wire tables' reserved
/// zero entry.
pub(crate) fn profile_req(
    service: &str,
    (sample_type, unit): (&str, &str),
    frames: &[(&str, &str)],
    stacks: &[&[i32]],
    samples: &[(u32, i64, i32)],
) -> ExportProfilesServiceRequest {
    // Strings: 0 "", 1 the sample type, 2 the unit, 3 the frame-type key,
    // then each frame's function name.
    let mut strings: Vec<String> = ["", sample_type, unit, "profile.frame.type"]
        .map(String::from)
        .to_vec();
    let mut functions = vec![Function::default()];
    let mut locations = vec![Location::default()];
    let mut attributes = vec![KeyValueAndUnit::default()];
    for (name, runtime) in frames {
        strings.push(name.to_string());
        functions.push(Function {
            name_strindex: strings.len() as i32 - 1,
            ..Default::default()
        });
        attributes.push(KeyValueAndUnit {
            key_strindex: 3,
            value: Some(AnyValue {
                value: Some(Av::StringValue(runtime.to_string())),
            }),
            unit_strindex: 0,
        });
        locations.push(Location {
            lines: vec![Line {
                function_index: functions.len() as i32 - 1,
                ..Default::default()
            }],
            attribute_indices: vec![attributes.len() as i32 - 1],
            ..Default::default()
        });
    }
    let mut stack_table = vec![Stack::default()];
    for stack in stacks {
        stack_table.push(Stack {
            location_indices: stack.iter().map(|f| f + 1).collect(),
        });
    }
    let samples = samples
        .iter()
        .map(|&(at_s, value, stack)| Sample {
            stack_index: stack + 1,
            values: vec![value],
            timestamps_unix_nano: vec![u64::from(at_s) * 1_000_000_000],
            ..Default::default()
        })
        .collect();
    ExportProfilesServiceRequest {
        resource_profiles: vec![ResourceProfiles {
            resource: Some(Resource {
                attributes: vec![KeyValue {
                    key: "service.name".into(),
                    value: Some(AnyValue {
                        value: Some(Av::StringValue(service.into())),
                    }),
                    key_strindex: 0,
                }],
                ..Default::default()
            }),
            scope_profiles: vec![ScopeProfiles {
                profiles: vec![Profile {
                    sample_type: Some(ValueType {
                        type_strindex: 1,
                        unit_strindex: 2,
                    }),
                    samples,
                    ..Default::default()
                }],
                ..Default::default()
            }],
            ..Default::default()
        }],
        dictionary: Some(ProfilesDictionary {
            string_table: strings,
            function_table: functions,
            location_table: locations,
            stack_table,
            attribute_table: attributes,
            ..Default::default()
        }),
    }
}

/// `request` with source information on some of its frames: each
/// `(frame, file, line)` of `sources` gives that frame of the request (by
/// position in its `frames`) the source file `file` on its function
/// (`Function.filename_strindex`) and the line number `line` on its
/// location (`Line.line`), as the eBPF profiler sends them for
/// interpreted and managed runtimes and for Go. The other frames keep
/// none, as native and kernel frames do.
pub(crate) fn with_sources(
    mut request: ExportProfilesServiceRequest,
    sources: &[(usize, &str, i64)],
) -> ExportProfilesServiceRequest {
    let dictionary = request
        .dictionary
        .as_mut()
        .expect("fixture requests carry a dictionary");
    for &(frame, file, line) in sources {
        dictionary.string_table.push(file.to_string());
        // Past the wire tables' reserved zero entry.
        dictionary.function_table[frame + 1].filename_strindex =
            dictionary.string_table.len() as i32 - 1;
        dictionary.location_table[frame + 1].lines[0].line = line;
    }
    request
}

/// `request` with a link table: each `(sample, trace, span)` of `links`
/// links that sample of the request (by position) to the span whose ids
/// are those bytes, repeated to the id's length. The other samples link
/// to nothing.
pub(crate) fn linked(
    mut request: ExportProfilesServiceRequest,
    links: &[(usize, u8, u8)],
) -> ExportProfilesServiceRequest {
    let mut table = vec![Link::default()];
    let samples = &mut request.resource_profiles[0].scope_profiles[0].profiles[0].samples;
    for &(sample, trace, span) in links {
        table.push(Link {
            trace_id: vec![trace; 16],
            span_id: vec![span; 8],
        });
        samples[sample].link_index = table.len() as i32 - 1;
    }
    request
        .dictionary
        .as_mut()
        .expect("fixture requests carry a dictionary")
        .link_table = table;
    request
}

/// A profiles WAL written from requests: its bytes and what a `Synced`
/// event would say of it.
pub(crate) struct WrittenWal {
    pub(crate) bytes: Vec<u8>,
    pub(crate) frame_count: u64,
    pub(crate) entry_count: u64,
}

/// Write `reqs` into a fresh profiles WAL — one frame per request through
/// the production recipe, no rotation limits, crc + compression on,
/// `b"test-meta"` content meta — and return its bytes and counts.
pub(crate) fn write_profiles_wal(reqs: Vec<ExportProfilesServiceRequest>) -> WrittenWal {
    let dir = tempfile::tempdir().unwrap();
    let config = wal::Config {
        rotation: wal::RotationConfig {
            max_entries: usize::MAX,
            max_file_size: ByteSize(u64::MAX),
            max_duration: None,
        },
        crc_enabled: true,
        compression_enabled: true,
    };
    let mut writer = wal::Writer::new(
        dir.path(),
        config,
        Arc::new(wal::SeqAllocator::ephemeral(0)),
        wal::FileStamp {
            pipeline_id: 1,
            payload_format: ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT,
        },
        wal::test_identity(),
    )
    .unwrap();
    let mut clock = MonotonicClock::new();
    let (mut frame_count, mut entry_count) = (0, 0);
    for r in reqs {
        let frame = ng_flatten::prepare_profile_frame(r, clock.now_ns().as_u64(), None).unwrap();
        assert!(frame.records > 0, "fixture requests carry samples");
        writer
            .write_frame(
                0,
                b"test-meta",
                &frame.data,
                wal::FrameMeta {
                    entry_count: frame.records,
                    ingestion_ns: clock.now_ns(),
                    log_ts_range: None,
                },
            )
            .unwrap();
        frame_count += 1;
        entry_count += frame.records as u64;
    }
    writer.shutdown_all().unwrap();
    let path = std::fs::read_dir(dir.path())
        .unwrap()
        .filter_map(Result::ok)
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "wal"))
        .expect("a wal file was written");
    WrittenWal {
        bytes: std::fs::read(path).unwrap(),
        frame_count,
        entry_count,
    }
}

/// Install `reqs` indexed as `tenant`'s local SFST of sequence `seq`: the
/// real bytes (`ng_index::index_profiles_range` over a fresh WAL — the
/// bytes file indexing writes) at the registry path, tracked with the
/// indexing's summary.
pub(crate) async fn install_sealed(
    registries: &Arc<RwLock<TenantRegistries>>,
    tenant: &str,
    seq: u64,
    reqs: Vec<ExportProfilesServiceRequest>,
) {
    let staging = tempfile::tempdir().unwrap();
    let wal_path = staging.path().join("staged.wal");
    let wal = write_profiles_wal(reqs);
    std::fs::write(&wal_path, &wal.bytes).unwrap();
    let range = wal::FrameRange::new(wal::HEADER_SIZE as u64, wal.bytes.len() as u64);
    let (summary, bytes) = ng_index::index_profiles_range(&wal_path, range).unwrap();

    let id = test_file_id(seq);
    let mut guard = registries.write().await;
    let reg = guard.get_or_create(&TenantId::from(tenant));
    let path = reg.sfst.file_path(id);
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(&path, &bytes).unwrap();
    reg.sfst.track(id, ByteSize(bytes.len() as u64), summary);
}

/// Write a real profiles WAL from `reqs` at the registry's path for
/// sequence `seq` and register it as an active synced WAL: `Created`,
/// then `Synced` with `valid_up_to` = the file length and the real frame
/// and entry counts. The event timestamps are dummies, never asserted on.
/// Returns the WAL's path.
pub(crate) async fn install_wal(
    registries: &Arc<RwLock<TenantRegistries>>,
    tenant: &str,
    seq: u64,
    reqs: Vec<ExportProfilesServiceRequest>,
) -> std::path::PathBuf {
    let wal = write_profiles_wal(reqs);
    let id = test_file_id(seq);
    let mut guard = registries.write().await;
    let reg = guard.get_or_create(&TenantId::from(tenant));
    let path = reg.wal.file_path(id);
    std::fs::create_dir_all(path.parent().unwrap()).unwrap();
    std::fs::write(&path, &wal.bytes).unwrap();
    reg.wal
        .apply_event(&wal::FileEvent::Created {
            file_id: id,
            created_at_ns: TimestampNs(1_000),
            content_meta: b"test-meta".to_vec(),
        })
        .unwrap();
    reg.wal
        .apply_event(&wal::FileEvent::Synced {
            file_id: id,
            valid_up_to: ByteSize(wal.bytes.len() as u64),
            frame_count: wal.frame_count,
            entry_count: wal.entry_count,
            min_timestamp_ns: TimestampNs(1),
            max_timestamp_ns: TimestampNs(u64::MAX),
        })
        .unwrap();
    path
}
