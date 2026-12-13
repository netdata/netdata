//! End-to-end profiles oracle: synthetic OTLP profiles requests prepared
//! through the shared recipe (`ng_flatten::prepare_profile_frame`), written
//! as WAL frames, indexed by the real `ng_index::index_profiles_file` /
//! `index_profiles_range`, and read back through `sfst::IndexReader`.
//!
//! Pins:
//!
//! - one row per sample, chronological across frames, with the `value` and
//!   `stack_id` columns row-aligned;
//! - the frames' stack dictionaries merge into one per-file dictionary: a
//!   stack two frames share is stored once, whatever its wire positions;
//! - resource, profile and sample attributes are queryable facets;
//! - the linked `trace_id`/`span_id` columns exist only when some sample is
//!   linked;
//! - file indexing and chunk indexing produce the same bytes;
//! - a WAL stamped with another signal's frame codec is refused.
//!
//! Not pinned here: flattening itself (`ng-flatten/src/profiles.rs`) and the
//! format layer (`sfst/src/tests/profiles.rs`).

use std::path::{Path, PathBuf};
use std::sync::Arc;

use file_registry::{ByteSize, MonotonicClock, TimestampNs};
use ng_index::{Metrics, index_profiles_file, index_profiles_range};
use opentelemetry_proto::tonic::collector::profiles::v1development::ExportProfilesServiceRequest;
use opentelemetry_proto::tonic::common::v1::{AnyValue, KeyValue, any_value::Value as Av};
use opentelemetry_proto::tonic::profiles::v1development::{
    Function, KeyValueAndUnit, Line, Link, Location, Profile, ProfilesDictionary, ResourceProfiles,
    Sample, ScopeProfiles, Stack, ValueType,
};
use opentelemetry_proto::tonic::resource::v1::Resource;
use sfst::query::Filter;
use sfst::{IndexReader, SpanId, TraceId};

const T0: u64 = 1_700_000_000_000_000_000;
const TRACE: [u8; 16] = [7; 16];
const SPAN: [u8; 8] = [9; 8];

/// `(timestamp offset from T0, value, wire stack index, linked)`.
type WireSample = (u64, i64, i32, bool);

/// A single-resource/single-scope/single-profile request of `sample_type`
/// (unit `count`) for service `checkout`. `frames` are `(function, runtime)`
/// pairs and `stacks` lists each stack's frame positions, leaf first; both
/// are 0-based here and shifted past the wire tables' reserved zero entry.
/// Linked samples reference the one link (`TRACE`/`SPAN`).
fn request(
    sample_type: &str,
    frames: &[(&str, &str)],
    stacks: &[&[i32]],
    samples: &[WireSample],
) -> ExportProfilesServiceRequest {
    // Strings: 0 "", 1 the sample type, 2 "count", 3 the frame-type key,
    // then each frame's function name and runtime.
    let mut strings: Vec<String> = ["", sample_type, "count", "profile.frame.type"]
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
        .map(|&(offset, value, stack, linked)| Sample {
            stack_index: stack + 1,
            link_index: i32::from(linked),
            values: vec![value],
            timestamps_unix_nano: vec![T0 + offset],
            ..Default::default()
        })
        .collect();
    ExportProfilesServiceRequest {
        resource_profiles: vec![ResourceProfiles {
            resource: Some(Resource {
                attributes: vec![KeyValue {
                    key: "service.name".into(),
                    value: Some(AnyValue {
                        value: Some(Av::StringValue("checkout".into())),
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
                    time_unix_nano: T0,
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
            link_table: vec![
                Link::default(),
                Link {
                    trace_id: TRACE.to_vec(),
                    span_id: SPAN.to_vec(),
                },
            ],
            ..Default::default()
        }),
    }
}

/// Two frames. They share the `[work, main]` stack at different wire
/// positions (and behind a different frame table); the second adds
/// `[read, main]`. Samples interleave in time across the frames, and only
/// the `T0 + 300` one is linked to a span when `linked`.
fn two_frames(linked: bool) -> Vec<ExportProfilesServiceRequest> {
    vec![
        request(
            "samples",
            &[("work", "native"), ("main", "native")],
            &[&[0, 1]],
            &[(300, 3, 0, linked), (100, 1, 0, false)],
        ),
        request(
            "cpu",
            &[("main", "native"), ("read", "kernel"), ("work", "native")],
            &[&[1, 0], &[2, 0]],
            &[(200, 2, 0, false), (400, 4, 1, false)],
        ),
    ]
}

fn work_main() -> u64 {
    ng_flatten::stack_id([("work", "native"), ("main", "native")].into_iter())
}

fn read_main() -> u64 {
    ng_flatten::stack_id([("read", "kernel"), ("main", "native")].into_iter())
}

/// Write one WAL frame per request into `dir` through the production recipe
/// (`prepare_profile_frame`) and return the WAL's path. Rotation is disabled
/// so every request lands in one `.wal` file — indexing consumes a single
/// WAL file.
fn write_wal(dir: &Path, reqs: Vec<ExportProfilesServiceRequest>) -> PathBuf {
    let seq = Arc::new(wal::SeqAllocator::ephemeral(0));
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
        dir,
        config,
        seq,
        wal::FileStamp {
            pipeline_id: 1,
            payload_format: ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT,
        },
        wal::test_identity(),
    )
    .unwrap();
    let mut clock = MonotonicClock::new();
    for r in reqs {
        let base = clock.now_ns().as_u64();
        let frame = ng_flatten::prepare_profile_frame(r, base, None).unwrap();
        assert!(frame.records > 0, "fixture requests carry samples");
        // The production content_meta: the version-tagged empty-ServiceStream
        // blob the unattributed stream carries (not a bare empty slice).
        let content_meta = otel_logs_identity::encode_content_meta(
            &otel_logs_identity::ServiceStream::new("", ""),
        )
        .expect("the empty identity always encodes");
        writer
            .write_frame(
                0,
                &content_meta,
                &frame.data,
                wal::FrameMeta {
                    entry_count: frame.records,
                    ingestion_ns: clock.now_ns(),
                    log_ts_range: None,
                },
            )
            .unwrap();
    }
    writer.shutdown_all().unwrap();
    sole_wal(dir)
}

fn sole_wal(dir: &Path) -> PathBuf {
    std::fs::read_dir(dir)
        .unwrap()
        .filter_map(Result::ok)
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "wal"))
        .expect("a wal file was written")
}

/// Index `reqs` both ways — a sealed file and an in-memory chunk over the
/// whole WAL — assert they agree, and return the bytes.
fn index_wal(reqs: Vec<ExportProfilesServiceRequest>) -> Vec<u8> {
    let dir = tempfile::tempdir().unwrap();
    let wal_path = write_wal(dir.path(), reqs);

    let out = dir.path().join("profiles.sfst");
    let (file_summary, size) = index_profiles_file(&wal_path, &out, &Metrics::new()).unwrap();
    let file_bytes = std::fs::read(&out).unwrap();
    assert_eq!(size, file_bytes.len() as u64);

    let len = std::fs::metadata(&wal_path).unwrap().len();
    let range = wal::FrameRange::new(wal::HEADER_SIZE as u64, len);
    let (range_summary, range_bytes) = index_profiles_range(&wal_path, range).unwrap();
    assert_eq!(range_summary, file_summary);
    assert_eq!(
        range_bytes, file_bytes,
        "chunk indexing must match file indexing over the same frames"
    );
    file_bytes
}

/// Count rows matching `filter` across all time.
fn count(reader: &IndexReader, filter: Filter) -> u64 {
    let bf = reader.compile_filter(&filter, None).unwrap();
    reader.matched_count(&bf, i64::MIN..i64::MAX).unwrap()
}

#[test]
fn samples_index_as_chronological_rows_with_columns_and_stacks() {
    let bytes = index_wal(two_frames(true));
    let idx = IndexReader::open(&bytes).unwrap();
    let t0 = T0 as i64;

    assert_eq!(idx.total_logs(), 4);
    assert_eq!(
        idx.load_timestamps().unwrap().as_slice(),
        [t0 + 100, t0 + 200, t0 + 300, t0 + 400]
    );
    assert_eq!(idx.values().unwrap().0, [1, 2, 3, 4]);
    let stacks: Vec<u64> = idx
        .stack_ids()
        .unwrap()
        .iter()
        .map(|s| s.as_u64())
        .collect();
    assert_eq!(stacks, [work_main(), read_main(), work_main(), work_main()]);

    // One dictionary for the file: the shared stack is stored once.
    assert!(idx.has_stack_dictionary());
    let dict = idx.stack_dictionary().unwrap();
    assert_eq!(dict.len(), 2);
    assert_eq!(
        dict.frames(work_main()).unwrap().collect::<Vec<_>>(),
        [("work", "native"), ("main", "native")]
    );
    assert_eq!(
        dict.frames(read_main()).unwrap().collect::<Vec<_>>(),
        [("read", "kernel"), ("main", "native")]
    );
    // Every row's stack resolves.
    assert!(stacks.iter().all(|&id| dict.frames(id).is_some()));

    // The sample's link, row-aligned; unlinked rows hold the unset id.
    let trace_ids: Vec<TraceId> = idx.trace_ids().unwrap().iter().collect();
    let span_ids: Vec<SpanId> = idx.span_ids().unwrap().iter().collect();
    let linked = [false, false, true, false];
    for (row, &linked) in linked.iter().enumerate() {
        let (trace, span) = if linked {
            (TraceId::from(TRACE), SpanId::from(SPAN))
        } else {
            (TraceId::UNSET, SpanId::UNSET)
        };
        assert_eq!((trace_ids[row], span_ids[row]), (trace, span), "row {row}");
    }

    // Profiles carry no trace structures.
    assert!(!idx.has_trace_id_index());
    assert!(!idx.has_trace_id_bloom());
    assert!(!idx.has_trace_rollup());
    assert!(!idx.has_event_index() && !idx.has_link_index());
}

#[test]
fn sample_facets_are_queryable() {
    let bytes = index_wal(two_frames(true));
    let idx = IndexReader::open(&bytes).unwrap();

    assert_eq!(count(&idx, Filter::new()), 4);
    assert_eq!(
        count(
            &idx,
            Filter::new().select("resource.attributes.service.name", "checkout")
        ),
        4
    );
    assert_eq!(count(&idx, Filter::new().select("profile.type", "cpu")), 2);
    assert_eq!(
        count(&idx, Filter::new().select("profile.type", "samples")),
        2
    );
    assert_eq!(
        count(&idx, Filter::new().select("profile.unit", "count")),
        4
    );
    assert_eq!(
        idx.field_values("profile.type").unwrap(),
        ["cpu", "samples"]
    );

    // The matched rows are the `cpu` frame's samples, by their values.
    let bf = idx
        .compile_filter(&Filter::new().select("profile.type", "cpu"), None)
        .unwrap();
    let positions = idx.matched_positions(&bf, i64::MIN..i64::MAX).unwrap();
    let values = idx.values().unwrap();
    let matched: Vec<i64> = positions.iter().map(|&p| values.0[p as usize]).collect();
    assert_eq!(matched, [2, 4]);
}

#[test]
fn unlinked_samples_write_no_id_columns() {
    let bytes = index_wal(two_frames(false));
    let idx = IndexReader::open(&bytes).unwrap();

    assert_eq!(
        idx.columns_table().names().collect::<Vec<_>>(),
        ["value", "stack_id"]
    );
    assert!(idx.trace_ids().is_err());
    assert!(idx.span_ids().is_err());
    assert_eq!(idx.values().unwrap().0, [1, 2, 3, 4]);
}

#[test]
fn profiles_indexing_refuses_traces_payload_format() {
    // PROFILES indexing must refuse a WAL stamped with the traces frame
    // codec — the cross-signal mixup the per-file format tag exists to catch.
    let dir = tempfile::tempdir().unwrap();
    let seq = Arc::new(wal::SeqAllocator::ephemeral(0));
    let mut writer = wal::Writer::new(
        dir.path(),
        wal::Config::default(),
        seq,
        wal::FileStamp {
            pipeline_id: 1,
            payload_format: ng_flatten::TRACE_FRAME_PAYLOAD_FORMAT,
        },
        wal::test_identity(),
    )
    .unwrap();
    writer
        .write_frame(
            0,
            &[],
            b"x",
            wal::FrameMeta {
                entry_count: 1,
                ingestion_ns: TimestampNs(1),
                log_ts_range: None,
            },
        )
        .unwrap();
    writer.shutdown_all().unwrap();
    let wal_path = sole_wal(dir.path());

    let refused = |result: Result<(), ng_index::Error>| match result {
        Err(ng_index::Error::PayloadFormat { found, expected }) => {
            assert_eq!(found, ng_flatten::TRACE_FRAME_PAYLOAD_FORMAT);
            assert_eq!(expected, ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT);
        }
        other => panic!("expected PayloadFormat rejection, got {other:?}"),
    };
    refused(index_profiles_file(&wal_path, &dir.path().join("p.sfst"), &Metrics::new()).map(drop));
    let len = std::fs::metadata(&wal_path).unwrap().len();
    let range = wal::FrameRange::new(wal::HEADER_SIZE as u64, len);
    refused(index_profiles_range(&wal_path, range).map(drop));
}

/// A WAL of the previous profiles frame codec (payload format 4: frames
/// without a source file), written by the code that had it, still
/// indexes: `checkout`'s cpu `[work, main]` and `[read, main]` and its
/// alloc_space `[work, main]` (the first WAL of the `sfsq` profiles
/// suite's world).
#[test]
fn a_wal_of_the_previous_frame_codec_still_indexes() {
    let wal_path = Path::new(env!("CARGO_MANIFEST_DIR")).join(
        "../sfsq/tests/data/profiles-v4/\
         11112222333344445555666677778888-9999aaaabbbbccccddddeeeeffff0000-00001-0000000001-0000000000000000.wal",
    );
    let header_format = wal::Reader::open(&wal_path)
        .unwrap()
        .header()
        .payload_format;
    assert_eq!(header_format, ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT_V4);
    assert_ne!(header_format, ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT);

    let dir = tempfile::tempdir().unwrap();
    let out = dir.path().join("old.sfst");
    let (summary, _) = index_profiles_file(&wal_path, &out, &Metrics::new()).unwrap();
    assert_eq!(summary.record_count, 4);
    let bytes = std::fs::read(&out).unwrap();
    let idx = IndexReader::open(&bytes).unwrap();
    assert_eq!(idx.values().unwrap().0, [10, 20, 1000, 5]);
    let dict = idx.stack_dictionary().unwrap();
    assert_eq!(dict.len(), 2);
    assert_eq!(
        dict.frames(work_main()).unwrap().collect::<Vec<_>>(),
        [("work", "native"), ("main", "native")]
    );
    assert_eq!(
        dict.frames(read_main()).unwrap().collect::<Vec<_>>(),
        [("read", "kernel"), ("main", "native")]
    );
    // No frame has a source file: no chunk for them.
    assert!(!idx.has_frame_sources() && dict.sources().is_empty());
}

/// The function's source file reaches the file's dictionary, and two
/// functions of one name in two files are two frames and two stacks.
#[test]
fn the_source_file_of_a_function_is_indexed() {
    let mut req = request(
        "cpu",
        &[("main", "native"), ("run", "cpython"), ("run", "cpython")],
        &[&[1, 0], &[2, 0]],
        &[(100, 1, 0, false), (200, 2, 1, false)],
    );
    let dictionary = req.dictionary.as_mut().unwrap();
    for (function, file) in [(2, "a.py"), (3, "b.py")] {
        dictionary.string_table.push(file.to_string());
        dictionary.function_table[function].filename_strindex =
            dictionary.string_table.len() as i32 - 1;
    }
    let bytes = index_wal(vec![req]);
    let idx = IndexReader::open(&bytes).unwrap();
    assert!(idx.has_frame_sources());
    let dict = idx.stack_dictionary().unwrap();
    let stacks: Vec<u64> = idx
        .stack_ids()
        .unwrap()
        .iter()
        .map(|s| s.as_u64())
        .collect();
    let id = |file| {
        ng_flatten::stack_id_with_files(
            [("run", "cpython", file), ("main", "native", "")].into_iter(),
        )
    };
    assert_eq!(stacks, [id("a.py"), id("b.py")]);
    let files = |id| -> Vec<(&str, &str)> {
        dict.frame_indexes(id)
            .unwrap()
            .iter()
            .map(|&f| (dict.frame(f).unwrap().0, dict.frame_file(f)))
            .collect()
    };
    assert_eq!(files(id("a.py")), [("run", "a.py"), ("main", "")]);
    assert_eq!(files(id("b.py")), [("run", "b.py"), ("main", "")]);
}
