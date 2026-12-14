//! The profiles engine over real WALs: OTLP profiles requests prepared
//! through the production recipe (`ng_flatten::prepare_profile_frame`),
//! written as WAL frames, some indexed into sealed files
//! (`ng_index::index_profiles_file`) and one left as a WAL tail, then
//! queried through `sfsq::profiles`.
//!
//! Pins: the total is the sum of the matching rows' values; each
//! condition op; window clipping; two profile types never mix; the view
//! reads the types and one type's aggregate in one pass; the timeline's
//! buckets sum to the total; stacks merge and resolve across files; a
//! tail answers as its sealed file would; the rows linked to a trace or a
//! span; the top functions; the suggestions of a selection; the stored
//! types; the breakdown by a grouping field (its sums against the total
//! and the timeline, absent fields, a baseline, the cut); the focus of an
//! engine aggregate; the source file of a function (two functions of one
//! name in two files; files written before source files were stored,
//! alone and with newer ones); and the partial statuses (failed and
//! unavailable sources, an unreadable dictionary, the work ceiling,
//! cancellation).

mod common;

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};

use file_registry::{ByteSize, MonotonicClock};
use opentelemetry_proto::tonic::collector::profiles::v1development::ExportProfilesServiceRequest;
use opentelemetry_proto::tonic::common::v1::{AnyValue, KeyValue, any_value::Value as Av};
use opentelemetry_proto::tonic::profiles::v1development::{
    Function, KeyValueAndUnit, Line, Link, Location, Profile, ProfilesDictionary, ResourceProfiles,
    Sample, ScopeProfiles, Stack, ValueType,
};
use opentelemetry_proto::tonic::resource::v1::Resource;
use tokio_util::sync::CancellationToken;

use common::{hide_chunk, rand_suffix, whole_range};
use sfsq::Source;
use sfsq::profiles::{
    Aggregate, Condition, DEFAULT_LIMITS, FocusTarget, GroupSum, Groups, Op, Opened,
    PROFILE_TYPE_FIELD, PROFILE_UNIT_FIELD, PartialReason, ProfileSfstCandidate, ProfileSource,
    ProfileType, ProfileUnavailable, ProfileWalTail, ProfilesRequestError, QueryStatus, Selection,
    SourceId, StoredType, SuggestQuery, SuggestedValue, Suggestions, TimeWindow, UNKNOWN_FRAME,
    WalCoverage, aggregate, aggregate_by, breakdown, build_focus, build_tree, open, stored_types,
    suggest, view, view_by,
};

const NS: i64 = 1_000_000_000;
/// Every sample of the world lies in `[T0, T0 + 200 s)`.
const T0_S: u32 = 1_700_000_000;
const T0: i64 = T0_S as i64 * NS;
const SERVICE: &str = "resource.attributes.service.name";

/// One request: `service`'s profile of `sample_type` in `unit`. `frames`
/// are `(function, runtime)` pairs, `stacks` list each stack's frame
/// positions leaf first, and `samples` are `(seconds after T0, value,
/// stack)`; all 0-based here and shifted past the wire tables' reserved
/// zero entry.
fn request(
    service: &str,
    (sample_type, unit): (&str, &str),
    frames: &[(&str, &str)],
    stacks: &[&[i32]],
    samples: &[(i64, i64, i32)],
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
        .map(|&(offset_s, value, stack)| Sample {
            stack_index: stack + 1,
            values: vec![value],
            timestamps_unix_nano: vec![(T0 + offset_s * NS) as u64],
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
                    time_unix_nano: T0 as u64,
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

/// `request` with a source file on some of its frames: each `(frame,
/// file)` names the file of that frame's function (by position in the
/// request's `frames`), and gives its location a line number, which is
/// not stored.
fn with_files(
    mut request: ExportProfilesServiceRequest,
    files: &[(usize, &str)],
) -> ExportProfilesServiceRequest {
    let dictionary = request.dictionary.as_mut().unwrap();
    for &(frame, file) in files {
        dictionary.string_table.push(file.to_string());
        dictionary.function_table[frame + 1].filename_strindex =
            dictionary.string_table.len() as i32 - 1;
        dictionary.location_table[frame + 1].lines[0].line = 10 + frame as i64;
    }
    request
}

/// A file of `tests/data/profiles-v4/`: written by the code before
/// source files were stored (WAL payload format 4; no `PSRC` chunk), from
/// the first two WALs of [`world_wals`] — `checkout` as its WAL, `cart`
/// as its sealed file.
fn v4_file(name: &str) -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("tests/data/profiles-v4")
        .join(name)
}

const V4_CHECKOUT_WAL: &str = "11112222333344445555666677778888-9999aaaabbbbccccddddeeeeffff0000-00001-0000000001-0000000000000000.wal";

/// Write one WAL frame per request into a fresh directory under `dir`
/// through the production recipe and return the one `.wal` file
/// (rotation disabled, CRC and compression on).
fn write_wal(dir: &Path, reqs: Vec<ExportProfilesServiceRequest>) -> PathBuf {
    let sub = dir.join(format!("wal-{}", rand_suffix()));
    std::fs::create_dir_all(&sub).unwrap();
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
        &sub,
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
    for r in reqs {
        let frame = ng_flatten::prepare_profile_frame(r, clock.now_ns().as_u64(), None).unwrap();
        assert!(frame.records > 0, "fixture requests carry samples");
        writer
            .write_frame(
                0,
                b"profiles",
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
    std::fs::read_dir(&sub)
        .unwrap()
        .filter_map(Result::ok)
        .map(|e| e.path())
        .find(|p| p.extension().is_some_and(|x| x == "wal"))
        .expect("a wal file was written")
}

/// Index `wal_path` into `<id>.sfst` under `dir` with the production
/// indexing function and return the sealed source over it.
fn sealed(dir: &Path, wal_path: &Path, id: &str) -> ProfileSource {
    let out = dir.join(format!("{id}.sfst"));
    ng_index::index_profiles_file(wal_path, &out, &ng_index::Metrics::new()).unwrap();
    sealed_at(&out, id)
}

/// A sealed source over an already-written `.sfst`.
fn sealed_at(path: &Path, id: &str) -> ProfileSource {
    let summary = sfst::read_summary(&std::fs::read(path).unwrap()).unwrap();
    ProfileSource::Sfst(ProfileSfstCandidate {
        source_id: SourceId::new(id.to_string()),
        summary,
        source: Source::File(path.to_owned()),
        coverage: None,
    })
}

/// The whole of a shut-down WAL as an un-indexed tail.
fn tail(wal_path: &Path, id: &str) -> ProfileSource {
    ProfileSource::Tail(ProfileWalTail {
        source_id: SourceId::new(id.to_string()),
        path: wal_path.to_owned(),
        coverage: WalCoverage {
            wal_id: wal_path.display().to_string().into(),
            range: whole_range(wal_path),
        },
    })
}

/// `request` with a link table: every sample of `links` (its position in
/// the request) links to that `(trace id byte, span id byte)`, each byte
/// repeated to the id's length; the other samples link to nothing.
fn linked(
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
    request.dictionary.as_mut().unwrap().link_table = table;
    request
}

fn trace_id(byte: u8) -> sfst::TraceId {
    sfst::TraceId::from([byte; 16])
}

fn span_id(byte: u8) -> sfst::SpanId {
    sfst::SpanId::from([byte; 8])
}

const CPU: (&str, &str) = ("cpu", "nanoseconds");
const ALLOC: (&str, &str) = ("alloc_space", "bytes");

/// The world's three WALs, in order:
///
/// - `checkout`: cpu `[work, main]` 10 @1s and 5 @61s, `[read, main]`
///   20 @2s; alloc_space `[work, main]` 1000 @3s.
/// - `cart`: cpu `[work, main]` 7 @4s (the stack `checkout` also has,
///   behind another frame table), `[gc, main]` 3 @5s.
/// - `checkout-canary`: cpu `[work, main]` 100 @6s, `[idle]` 1 @120s.
///
/// cpu: 7 rows, 146 in total.
fn world_wals(dir: &Path) -> [PathBuf; 3] {
    let checkout = write_wal(
        dir,
        vec![
            request(
                "checkout",
                CPU,
                &[("work", "native"), ("main", "native"), ("read", "kernel")],
                &[&[0, 1], &[2, 1]],
                &[(1, 10, 0), (2, 20, 1), (61, 5, 0)],
            ),
            request(
                "checkout",
                ALLOC,
                &[("work", "native"), ("main", "native")],
                &[&[0, 1]],
                &[(3, 1000, 0)],
            ),
        ],
    );
    let cart = write_wal(
        dir,
        vec![request(
            "cart",
            CPU,
            &[("main", "native"), ("gc", "jvm"), ("work", "native")],
            &[&[2, 0], &[1, 0]],
            &[(4, 7, 0), (5, 3, 1)],
        )],
    );
    let canary = write_wal(
        dir,
        vec![request(
            "checkout-canary",
            CPU,
            &[("work", "native"), ("main", "native"), ("idle", "kernel")],
            &[&[0, 1], &[2]],
            &[(6, 100, 0), (120, 1, 1)],
        )],
    );
    [checkout, cart, canary]
}

/// The world as the ledger would hand it over: two sealed files and the
/// newest WAL as a tail.
fn world(dir: &Path) -> Vec<ProfileSource> {
    let [checkout, cart, canary] = world_wals(dir);
    vec![
        sealed(dir, &checkout, "checkout"),
        sealed(dir, &cart, "cart"),
        tail(&canary, "canary-tail"),
    ]
}

fn stack(frames: &[(&str, &str)]) -> u64 {
    ng_flatten::stack_id(frames.iter().copied())
}

fn work_main() -> u64 {
    stack(&[("work", "native"), ("main", "native")])
}

fn read_main() -> u64 {
    stack(&[("read", "kernel"), ("main", "native")])
}

fn gc_main() -> u64 {
    stack(&[("gc", "jvm"), ("main", "native")])
}

fn idle() -> u64 {
    stack(&[("idle", "kernel")])
}

/// `[T0 + after, T0 + before)` seconds.
fn window(after_s: i64, before_s: i64) -> TimeWindow {
    TimeWindow::new(T0 + after_s * NS, T0 + before_s * NS).unwrap()
}

/// The whole world.
fn everything() -> TimeWindow {
    window(0, 200)
}

fn opened(sources: Vec<ProfileSource>) -> Opened {
    open(
        sources,
        everything(),
        &CancellationToken::new(),
        &Arc::new(AtomicUsize::new(0)),
    )
    .unwrap()
}

fn condition(key: &str, op: Op, values: &[&str]) -> Condition {
    Condition {
        key: key.to_string(),
        op,
        values: values.iter().map(|v| v.to_string()).collect(),
    }
}

/// The cpu aggregate of `selection`, no timeline.
fn cpu(opened: &Opened, selection: &Selection) -> Aggregate {
    aggregate(
        opened,
        selection,
        "cpu",
        None,
        DEFAULT_LIMITS,
        &CancellationToken::new(),
    )
    .unwrap()
}

/// A stack's frames as `(name, kind)` pairs, leaf first.
fn frames(aggregate: &Aggregate, id: u64) -> Vec<(String, String)> {
    aggregate
        .frames_of(id)
        .expect("the aggregate holds the stack")
        .map(|f| (f.name.to_string(), f.kind.to_string()))
        .collect()
}

/// An aggregate's stacks with their values and resolved frames (ordered
/// by id), its timeline, rows and total, and its status: what it says,
/// whatever order its frame table is in.
type Content = (
    Vec<(u64, i64, Vec<(String, String)>)>,
    Option<Vec<i64>>,
    (u64, i64),
    QueryStatus,
);

fn content(aggregate: &Aggregate) -> Content {
    assert_eq!(aggregate.stacks.len(), aggregate.by_stack.len());
    let mut stacks: Vec<_> = aggregate
        .by_stack
        .iter()
        .map(|(&id, &value)| (id, value, frames(aggregate, id)))
        .collect();
    stacks.sort_unstable();
    (
        stacks,
        aggregate.timeline.clone(),
        (aggregate.rows, aggregate.total),
        aggregate.status.clone(),
    )
}

/// What a selection holds per profile type, and the status of the pass.
#[derive(Debug, PartialEq)]
struct Types {
    types: Vec<ProfileType>,
    status: QueryStatus,
}

/// The types of the view of `selection` with no type asked for.
fn profile_types(
    opened: &Opened,
    selection: &Selection,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<Types, ProfilesRequestError> {
    view(opened, selection, None, None, limits, cancel).map(|view| Types {
        types: view.types,
        status: view.aggregate.status,
    })
}

/// A suggestion request over every row of `window`.
fn suggest_query(
    window: TimeWindow,
    key: Option<&str>,
    term: Option<&str>,
    max_items: usize,
) -> SuggestQuery {
    SuggestQuery {
        selection: Selection::new(window),
        profile_type: None,
        key: key.map(String::from),
        term: term.map(String::from),
        max_items,
    }
}

fn pairs(frames: &[(&str, &str)]) -> Vec<(String, String)> {
    frames
        .iter()
        .map(|(n, k)| (n.to_string(), k.to_string()))
        .collect()
}

#[test]
fn the_total_is_the_sum_of_the_matching_rows_across_sealed_files_and_the_tail() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    assert_eq!(opened.len(), 3);

    let data = cpu(&opened, &Selection::new(everything()));
    assert_eq!(data.status, QueryStatus::Complete);
    assert_eq!((data.rows, data.total), (7, 146));
    assert_eq!(
        data.by_stack,
        HashMap::from([
            // 10 + 5 (checkout), 7 (cart), 100 (the tail): one id in
            // every file.
            (work_main(), 122),
            (read_main(), 20),
            (gc_main(), 3),
            (idle(), 1),
        ])
    );
    assert_eq!(data.by_stack.values().sum::<i64>(), data.total);
    assert_eq!(data.timeline, None);

    // Every stack resolves, whichever file holds it; leaf first.
    assert_eq!(data.stacks.len(), 4);
    assert_eq!(
        frames(&data, work_main()),
        pairs(&[("work", "native"), ("main", "native")])
    );
    assert_eq!(
        frames(&data, read_main()),
        pairs(&[("read", "kernel"), ("main", "native")])
    );
    assert_eq!(
        frames(&data, gc_main()),
        pairs(&[("gc", "jvm"), ("main", "native")])
    );
    assert_eq!(frames(&data, idle()), pairs(&[("idle", "kernel")]));
}

#[test]
fn two_profile_types_never_mix() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let selection = Selection::new(everything());
    let cancel = CancellationToken::new();

    let types = profile_types(&opened, &selection, DEFAULT_LIMITS, &cancel).unwrap();
    assert_eq!(types.status, QueryStatus::Complete);
    assert_eq!(
        types.types,
        vec![
            ProfileType {
                name: "cpu".into(),
                unit: "nanoseconds".into(),
                rows: 7,
                total: 146,
            },
            ProfileType {
                name: "alloc_space".into(),
                unit: "bytes".into(),
                rows: 1,
                total: 1000,
            },
        ]
    );

    let alloc = aggregate(
        &opened,
        &selection,
        "alloc_space",
        None,
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!((alloc.rows, alloc.total), (1, 1000));
    assert_eq!(alloc.by_stack, HashMap::from([(work_main(), 1000)]));

    // A type nothing carries is an empty answer, not an error.
    let none = aggregate(&opened, &selection, "wall", None, DEFAULT_LIMITS, &cancel).unwrap();
    assert_eq!((none.rows, none.total), (0, 0));
    assert!(none.by_stack.is_empty() && none.stacks.is_empty());
    assert_eq!(none.status, QueryStatus::Complete);

    // The types follow the selection.
    let cart = selection.conditions(vec![condition(SERVICE, Op::Eq, &["cart"])]);
    let types = profile_types(&opened, &cart, DEFAULT_LIMITS, &cancel).unwrap();
    assert_eq!(
        types.types,
        vec![ProfileType {
            name: "cpu".into(),
            unit: "nanoseconds".into(),
            rows: 2,
            total: 10,
        }]
    );
}

#[test]
fn each_condition_op_selects_its_rows() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let total = |conditions: Vec<Condition>| {
        let data = cpu(
            &opened,
            &Selection::new(everything()).conditions(conditions),
        );
        assert_eq!(data.status, QueryStatus::Complete);
        assert_eq!(data.by_stack.values().sum::<i64>(), data.total);
        (data.rows, data.total)
    };

    assert_eq!(
        total(vec![condition(SERVICE, Op::Eq, &["checkout"])]),
        (3, 35)
    );
    // Several values OR.
    assert_eq!(
        total(vec![condition(SERVICE, Op::Eq, &["checkout", "cart"])]),
        (5, 45)
    );
    assert_eq!(
        total(vec![condition(SERVICE, Op::Ne, &["checkout"])]),
        (4, 111)
    );
    assert_eq!(
        total(vec![condition(SERVICE, Op::Ne, &["checkout", "cart"])]),
        (2, 101)
    );
    // A substring, case-insensitively.
    assert_eq!(
        total(vec![condition(SERVICE, Op::Contains, &["CHECK"])]),
        (5, 136)
    );
    // Several substrings OR.
    assert_eq!(
        total(vec![condition(SERVICE, Op::Contains, &["art", "canary"])]),
        (4, 111)
    );
    assert_eq!(
        total(vec![condition(SERVICE, Op::NotContains, &["check"])]),
        (2, 10)
    );
    assert_eq!(
        total(vec![condition(
            SERVICE,
            Op::NotContains,
            &["canary", "art"]
        )]),
        (3, 35)
    );
    // Conditions AND.
    assert_eq!(
        total(vec![
            condition(SERVICE, Op::Contains, &["check", "cart"]),
            condition(SERVICE, Op::Ne, &["checkout"]),
            condition(PROFILE_UNIT_FIELD, Op::Eq, &["nanoseconds"]),
        ]),
        (4, 111)
    );
    // A field no row carries: a positive condition selects nothing, and
    // so does a negated one (it needs the field present).
    assert_eq!(
        total(vec![condition("attributes.nope", Op::Eq, &["x"])]),
        (0, 0)
    );
    assert_eq!(
        total(vec![condition("attributes.nope", Op::Ne, &["x"])]),
        (0, 0)
    );
    // The profile type is a field like any other; one contradicting the
    // aggregate's type selects nothing.
    assert_eq!(
        total(vec![condition(
            PROFILE_TYPE_FIELD,
            Op::Eq,
            &["alloc_space"]
        )]),
        (0, 0)
    );
}

#[test]
fn malformed_requests_are_typed_errors() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let run = |selection: &Selection, profile_type: &str, grid| {
        aggregate(
            &opened,
            selection,
            profile_type,
            grid,
            DEFAULT_LIMITS,
            &cancel,
        )
        .map(|_| ())
    };
    let all = Selection::new(everything());

    let no_key = all.clone().conditions(vec![condition("", Op::Eq, &["x"])]);
    assert!(matches!(
        no_key.validate(),
        Err(ProfilesRequestError::EmptyKey)
    ));
    assert!(matches!(
        run(&no_key, "cpu", None),
        Err(ProfilesRequestError::EmptyKey)
    ));
    assert!(matches!(
        profile_types(&opened, &no_key, DEFAULT_LIMITS, &cancel),
        Err(ProfilesRequestError::EmptyKey)
    ));
    let no_values = all
        .clone()
        .conditions(vec![condition(SERVICE, Op::Eq, &[])]);
    assert!(matches!(
        run(&no_values, "cpu", None),
        Err(ProfilesRequestError::NoValues { .. })
    ));
    assert!(matches!(
        run(&all, "", None),
        Err(ProfilesRequestError::EmptyProfileType)
    ));
    assert!(matches!(
        run(&all, "cpu", Some(sfst::Grid::new(T0, 0, 3))),
        Err(ProfilesRequestError::EmptyGrid)
    ));
    assert!(matches!(
        run(&all, "cpu", Some(sfst::Grid::new(T0, i64::MAX, 3))),
        Err(ProfilesRequestError::GridOverflow)
    ));

    // A duplicated source is refused before anything is read.
    let [checkout, ..] = world_wals(dir.path());
    let twice = vec![tail(&checkout, "same"), tail(&checkout, "same")];
    assert!(matches!(
        open(twice, everything(), &cancel, &Arc::new(AtomicUsize::new(0))),
        Err(ProfilesRequestError::SourceSet(_))
    ));
}

#[test]
fn the_window_clips_rows_by_their_timestamp() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    // Half-open: the row at 2 s is in, the one at 6 s is out; the
    // alloc_space row at 3 s is another type.
    let data = cpu(&opened, &Selection::new(window(2, 6)));
    assert_eq!((data.rows, data.total), (3, 30));
    assert_eq!(
        data.by_stack,
        HashMap::from([(read_main(), 20), (work_main(), 7), (gc_main(), 3)])
    );
    // Only the stacks of counted rows are resolved.
    assert_eq!(data.stacks.len(), 3);

    let nothing = cpu(&opened, &Selection::new(window(130, 200)));
    assert_eq!((nothing.rows, nothing.total), (0, 0));
    assert_eq!(nothing.status, QueryStatus::Complete);
}

#[test]
fn the_timeline_buckets_sum_to_the_total() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let grid = sfst::Grid::new(T0, 60 * NS, 3);
    let selection = Selection::new(window(0, 180));

    let data = aggregate(
        &opened,
        &selection,
        "cpu",
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(data.timeline, Some(vec![140, 5, 1]));
    assert_eq!(
        data.timeline.as_ref().unwrap().iter().sum::<i64>(),
        data.total
    );

    // Under a condition too.
    let checkout = selection
        .clone()
        .conditions(vec![condition(SERVICE, Op::Eq, &["checkout"])]);
    let data = aggregate(
        &opened,
        &checkout,
        "cpu",
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(data.timeline, Some(vec![30, 5, 0]));
    assert_eq!(data.total, 35);

    // A grid narrower than the window buckets only what it holds; the
    // total is the window's.
    let first_minute = sfst::Grid::new(T0, 30 * NS, 2);
    let data = aggregate(
        &opened,
        &selection,
        "cpu",
        Some(first_minute),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(data.timeline, Some(vec![140, 0]));
    assert_eq!(data.total, 146);
}

#[test]
fn a_tail_answers_as_its_sealed_file_does() {
    let dir = tempfile::tempdir().unwrap();
    let [checkout, cart, canary] = world_wals(dir.path());
    let grid = sfst::Grid::new(T0, 60 * NS, 3);
    let selection = Selection::new(window(0, 180)).conditions(vec![condition(
        SERVICE,
        Op::Contains,
        &["check"],
    )]);
    let run = |sources: Vec<ProfileSource>| {
        let opened = opened(sources);
        let cancel = CancellationToken::new();
        let data = aggregate(
            &opened,
            &selection,
            "cpu",
            Some(grid),
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap();
        (
            content(&data),
            profile_types(&opened, &selection, DEFAULT_LIMITS, &cancel).unwrap(),
        )
    };
    let all_sealed = run(vec![
        sealed(dir.path(), &checkout, "a"),
        sealed(dir.path(), &cart, "b"),
        sealed(dir.path(), &canary, "c"),
    ]);
    let all_tails = run(vec![
        tail(&checkout, "a"),
        tail(&cart, "b"),
        tail(&canary, "c"),
    ]);
    assert_eq!(all_sealed, all_tails);
    assert_eq!(all_sealed.0.2, (5, 136));
}

#[test]
fn the_tree_of_an_engine_aggregate_is_exact() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let current = cpu(&opened, &Selection::new(everything()));
    let baseline = cpu(
        &opened,
        &Selection::new(everything()).conditions(vec![condition(SERVICE, Op::Eq, &["checkout"])]),
    );

    let (tree, top) = build_tree(&current, Some(&baseline), 100, 3);
    let rows: Vec<(String, &str, i64, i64, i64, i64)> = (0..tree.len())
        .map(|i| {
            let mut path = tree.names[tree.name[i] as usize].clone();
            let mut at = tree.parent[i];
            while at >= 0 {
                path = format!("{}/{path}", tree.names[tree.name[at as usize] as usize]);
                at = tree.parent[at as usize];
            }
            (
                path,
                tree.names[tree.kind[i] as usize].as_str(),
                tree.self_value[i],
                tree.total_value[i],
                tree.baseline_self.as_ref().unwrap()[i],
                tree.baseline_total.as_ref().unwrap()[i],
            )
        })
        .collect();
    let row = |path: &str, kind, s, t, bs, bt| (path.to_string(), kind, s, t, bs, bt);
    assert_eq!(
        rows,
        vec![
            row("all", "", 0, 146, 0, 35),
            row("all/main", "native", 0, 145, 0, 35),
            row("all/main/work", "native", 122, 122, 15, 15),
            row("all/main/read", "kernel", 20, 20, 20, 20),
            row("all/main/gc", "jvm", 3, 3, 0, 0),
            row("all/idle", "kernel", 1, 1, 0, 0),
        ]
    );
    assert_eq!(tree.total_value[0], current.total);
    assert_eq!(tree.baseline_total.as_ref().unwrap()[0], baseline.total);

    // The top functions of the same stacks: `main` is in every stack
    // but one, and is the leaf of none.
    let functions: Vec<(&str, &str, i64, i64, i64, i64)> = (0..top.len())
        .map(|i| {
            (
                tree.names[top.name[i] as usize].as_str(),
                tree.names[top.kind[i] as usize].as_str(),
                top.self_value[i],
                top.total_value[i],
                top.baseline_self.as_ref().unwrap()[i],
                top.baseline_total.as_ref().unwrap()[i],
            )
        })
        .collect();
    assert_eq!(
        functions,
        vec![
            ("work", "native", 122, 122, 15, 15),
            ("read", "kernel", 20, 20, 20, 20),
            ("gc", "jvm", 3, 3, 0, 0),
        ]
    );
}

#[test]
fn suggestions_list_keys_and_values() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let ask = |window, key: Option<&str>, term: Option<&str>, max_items| {
        suggest(
            &opened,
            &suggest_query(window, key, term, max_items),
            &cancel,
        )
        .unwrap()
    };

    let keys = ask(everything(), None, None, 100);
    assert_eq!(keys.status, QueryStatus::Complete);
    assert!(!keys.truncated);
    let Suggestions::Keys(names) = &keys.items else {
        panic!("keys were asked for");
    };
    for expected in [SERVICE, PROFILE_TYPE_FIELD, PROFILE_UNIT_FIELD] {
        assert!(
            names.iter().any(|n| n == expected),
            "{expected} in {names:?}"
        );
    }
    assert!(names.is_sorted());
    assert!(names.iter().all(|n| !n.starts_with('_')));

    // A term narrows, case-insensitively; a cut says so.
    let keys = ask(everything(), None, Some("PROFILE."), 100);
    assert_eq!(
        keys.items,
        Suggestions::Keys(vec![PROFILE_TYPE_FIELD.into(), PROFILE_UNIT_FIELD.into()])
    );
    let keys = ask(everything(), None, Some("profile."), 1);
    assert_eq!(
        keys.items,
        Suggestions::Keys(vec![PROFILE_TYPE_FIELD.into()])
    );
    assert!(keys.truncated);

    let value = |value: &str, rows| SuggestedValue {
        value: value.into(),
        rows,
    };
    // Rows of every profile type; most rows first, then by value.
    let values = ask(everything(), Some(SERVICE), None, 100);
    assert_eq!(
        values.items,
        Suggestions::Values(vec![
            value("checkout", 4),
            value("cart", 2),
            value("checkout-canary", 2),
        ])
    );
    assert!(!values.truncated);
    let values = ask(everything(), Some(SERVICE), Some("Check"), 1);
    assert_eq!(
        values.items,
        Suggestions::Values(vec![value("checkout", 4)])
    );
    assert!(values.truncated);
    // Rows are counted inside the window; a value with none is left out.
    let values = ask(window(4, 100), Some(SERVICE), None, 100);
    assert_eq!(
        values.items,
        Suggestions::Values(vec![
            value("cart", 2),
            value("checkout", 1),
            value("checkout-canary", 1),
        ])
    );
    let values = ask(everything(), Some(PROFILE_TYPE_FIELD), None, 100);
    assert_eq!(
        values.items,
        Suggestions::Values(vec![value("cpu", 7), value("alloc_space", 1)])
    );
    // A field nothing holds has no values.
    let values = ask(everything(), Some("attributes.nope"), None, 100);
    assert_eq!(values.items, Suggestions::Values(Vec::new()));

    let bad = |key: Option<&str>, max_items| {
        suggest(
            &opened,
            &suggest_query(everything(), key, None, max_items),
            &cancel,
        )
    };
    assert!(matches!(bad(None, 0), Err(ProfilesRequestError::ZeroItems)));
    assert!(matches!(
        bad(Some(""), 10),
        Err(ProfilesRequestError::EmptyKey)
    ));
}

#[test]
fn broken_and_unavailable_sources_are_partial_and_the_rest_still_count() {
    let dir = tempfile::tempdir().unwrap();
    let mut sources = world(dir.path());
    // Bytes that are not an SFST, a file that is not there, a remote
    // file that could not be fetched — and a remote file outside the
    // window, which is no reason at all.
    let summary = |min_s, max_s| sfst::Summary {
        min_timestamp_s: min_s,
        max_timestamp_s: max_s,
        record_count: 1,
        content_meta: Vec::new(),
    };
    let garbage = dir.path().join("garbage.sfst");
    std::fs::write(&garbage, b"not an sfst at all").unwrap();
    for (id, path) in [
        ("garbage", garbage),
        ("missing", dir.path().join("no.sfst")),
    ] {
        sources.push(ProfileSource::Sfst(ProfileSfstCandidate {
            source_id: SourceId::new(id),
            summary: summary(T0_S, T0_S + 10),
            source: Source::File(path),
            coverage: None,
        }));
    }
    sources.push(ProfileSource::Unavailable(ProfileUnavailable {
        source_id: SourceId::new("remote"),
        summary: summary(T0_S, T0_S + 10),
    }));
    sources.push(ProfileSource::Unavailable(ProfileUnavailable {
        source_id: SourceId::new("remote-old"),
        summary: summary(T0_S - 1000, T0_S - 900),
    }));
    let progress = Arc::new(AtomicUsize::new(0));
    let cancel = CancellationToken::new();
    let opened = open(sources, everything(), &cancel, &progress).unwrap();
    // One tick per source, readable or not.
    assert_eq!(progress.load(Ordering::Relaxed), 7);
    // The missing file fails at open, the garbage one when read.
    assert_eq!(opened.len(), 4);

    let partial = QueryStatus::Partial(
        [
            PartialReason::SourceFailure,
            PartialReason::RemoteUnavailable,
        ]
        .into(),
    );
    let data = cpu(&opened, &Selection::new(everything()));
    assert_eq!(data.status, partial);
    assert_eq!((data.rows, data.total), (7, 146));
    let types = profile_types(
        &opened,
        &Selection::new(everything()),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(types.status, partial);
    assert_eq!(types.types.len(), 2);
    let keys = suggest(
        &opened,
        &suggest_query(everything(), None, None, 10),
        &cancel,
    )
    .unwrap();
    assert_eq!(keys.status, partial);
}

#[test]
fn a_stack_its_file_cannot_resolve_is_one_unknown_frame() {
    let dir = tempfile::tempdir().unwrap();
    let [checkout, cart, _] = world_wals(dir.path());
    let checkout_sfst = dir.path().join("checkout.sfst");
    ng_index::index_profiles_file(&checkout, &checkout_sfst, &ng_index::Metrics::new()).unwrap();
    // The file loses its dictionary chunk: its rows still count.
    hide_chunk(&checkout_sfst, *b"PDIC");

    let alone = opened(vec![sealed_at(&checkout_sfst, "checkout")]);
    let data = cpu(&alone, &Selection::new(everything()));
    assert_eq!(data.status, QueryStatus::Complete);
    assert_eq!((data.rows, data.total), (3, 35));
    let unknown = pairs(&[(UNKNOWN_FRAME, "")]);
    assert_eq!(frames(&data, work_main()), unknown);
    assert_eq!(frames(&data, read_main()), unknown);
    let (tree, _) = build_tree(&data, None, 100, 0);
    assert_eq!(tree.names, vec!["all", "", UNKNOWN_FRAME]);
    assert_eq!(tree.total_value, vec![35, 35]);

    // Another file that holds the stack names it, whichever is read
    // first; the stack only the damaged file has stays unknown.
    for (damaged, whole) in [("a", "b"), ("b", "a")] {
        let both = opened(vec![
            sealed_at(&checkout_sfst, damaged),
            sealed(dir.path(), &cart, whole),
        ]);
        let data = cpu(&both, &Selection::new(everything()));
        assert_eq!((data.rows, data.total), (5, 45));
        assert_eq!(
            frames(&data, work_main()),
            pairs(&[("work", "native"), ("main", "native")])
        );
        assert_eq!(frames(&data, read_main()), unknown);
    }
}

#[test]
fn the_work_ceiling_leaves_out_the_older_sources() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    // Room for the tail's two rows and the next file's two, not for the
    // oldest file's three.
    let limits = sfst::ScanLimits {
        rows: 4,
        ..DEFAULT_LIMITS
    };
    let selection = Selection::new(everything());
    let data = aggregate(&opened, &selection, "cpu", None, limits, &cancel).unwrap();
    assert_eq!(
        data.status,
        QueryStatus::Partial([PartialReason::WorkCeiling].into())
    );
    // Newest first: the tail (101), then by summary end the file ending
    // at 61 s — over the ceiling, so the walk stops there.
    assert_eq!((data.rows, data.total), (2, 101));

    let types = profile_types(&opened, &selection, limits, &cancel).unwrap();
    assert_eq!(
        types.status,
        QueryStatus::Partial([PartialReason::WorkCeiling].into())
    );
}

#[test]
fn cancellation_is_all_or_empty() {
    let dir = tempfile::tempdir().unwrap();
    let sources = world(dir.path());
    let live = CancellationToken::new();
    let cancelled = CancellationToken::new();
    cancelled.cancel();
    let reason = QueryStatus::Partial([PartialReason::Cancelled].into());
    let grid = Some(sfst::Grid::new(T0, 60 * NS, 3));
    let selection = Selection::new(everything());

    // Cancelled between operations: each answers empty.
    let opened = opened(sources.clone());
    let data = aggregate(&opened, &selection, "cpu", grid, DEFAULT_LIMITS, &cancelled).unwrap();
    assert_eq!(data.status, reason);
    assert_eq!((data.rows, data.total), (0, 0));
    assert!(data.by_stack.is_empty() && data.stacks.is_empty());
    assert_eq!(data.timeline, Some(vec![0, 0, 0]));
    let types = profile_types(&opened, &selection, DEFAULT_LIMITS, &cancelled).unwrap();
    assert_eq!((types.types.len(), types.status), (0, reason.clone()));

    // Cancelled before the open: nothing is opened, and every operation
    // over the set says why it is empty.
    let nothing = open(
        sources,
        everything(),
        &cancelled,
        &Arc::new(AtomicUsize::new(0)),
    )
    .unwrap();
    assert!(nothing.is_empty());
    let data = aggregate(&nothing, &selection, "cpu", None, DEFAULT_LIMITS, &live).unwrap();
    assert_eq!((data.rows, data.status), (0, reason.clone()));
    let keys = suggest(
        &nothing,
        &suggest_query(everything(), None, None, 10),
        &live,
    )
    .unwrap();
    assert_eq!(keys.items, Suggestions::Keys(Vec::new()));
    assert_eq!(keys.status, reason);
}

#[test]
fn one_view_pass_answers_the_types_and_one_type() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let grid = Some(sfst::Grid::new(T0, 60 * NS, 3));
    let selection = Selection::new(everything());
    let ask = |selection: &Selection, profile_type| {
        view(
            &opened,
            selection,
            profile_type,
            grid,
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap()
    };
    let alone = |selection: &Selection, profile_type| {
        aggregate(
            &opened,
            selection,
            profile_type,
            grid,
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap()
    };

    // No type asked for: the one with the most rows, and exactly what
    // reading that type alone answers.
    let default = ask(&selection, None);
    assert_eq!(default.profile_type.as_deref(), Some("cpu"));
    assert_eq!(
        default
            .types
            .iter()
            .map(|t| (&*t.name, t.rows, t.total))
            .collect::<Vec<_>>(),
        vec![("cpu", 7, 146), ("alloc_space", 1, 1000)]
    );
    assert_eq!(
        content(&default.aggregate),
        content(&alone(&selection, "cpu"))
    );
    assert_eq!(default.aggregate.timeline, Some(vec![140, 5, 1]));

    // An asked type is read whatever its rank; the types stay those of
    // the selection.
    let alloc = ask(&selection, Some("alloc_space"));
    assert_eq!(alloc.profile_type.as_deref(), Some("alloc_space"));
    assert_eq!(alloc.types, default.types);
    assert_eq!(
        content(&alloc.aggregate),
        content(&alone(&selection, "alloc_space"))
    );
    assert_eq!((alloc.aggregate.rows, alloc.aggregate.total), (1, 1000));
    // Only the stacks of the type read.
    assert_eq!(alloc.aggregate.stacks.len(), 1);

    // A type the selection does not hold reads as nothing; the types
    // still list what it holds.
    let wall = ask(&selection, Some("wall"));
    assert_eq!(wall.profile_type.as_deref(), Some("wall"));
    assert_eq!(wall.types, default.types);
    assert_eq!((wall.aggregate.rows, wall.aggregate.total), (0, 0));
    assert!(wall.aggregate.by_stack.is_empty() && wall.aggregate.stacks.is_empty());
    assert_eq!(wall.aggregate.timeline, Some(vec![0, 0, 0]));

    // Conditions narrow both; nothing selected is no type at all.
    let cart = selection
        .clone()
        .conditions(vec![condition(SERVICE, Op::Eq, &["cart"])]);
    let narrowed = ask(&cart, None);
    assert_eq!(narrowed.types.len(), 1);
    assert_eq!(content(&narrowed.aggregate), content(&alone(&cart, "cpu")));
    let nobody = selection
        .clone()
        .conditions(vec![condition(SERVICE, Op::Eq, &["nobody"])]);
    let empty = ask(&nobody, None);
    assert_eq!((empty.profile_type, empty.types.len()), (None, 0));
    assert_eq!(empty.aggregate.status, QueryStatus::Complete);

    assert!(matches!(
        view(&opened, &selection, Some(""), None, DEFAULT_LIMITS, &cancel),
        Err(ProfilesRequestError::EmptyProfileType)
    ));
}

/// Two WALs: one whose samples link to spans, one with no link at all.
///
/// - linked: cpu `[work, main]` 10 @1s (trace 1, span 1), 20 @2s (trace
///   1, span 2), 30 @3s (trace 2, span 3), 40 @4s (no link).
/// - plain: cpu `[work, main]` 5 @5s.
fn linked_wals(dir: &Path) -> [PathBuf; 2] {
    let frames = [("work", "native"), ("main", "native")];
    let linked_wal = write_wal(
        dir,
        vec![linked(
            request(
                "checkout",
                CPU,
                &frames,
                &[&[0, 1]],
                &[(1, 10, 0), (2, 20, 0), (3, 30, 0), (4, 40, 0)],
            ),
            &[(0, 1, 1), (1, 1, 2), (2, 2, 3)],
        )],
    );
    let plain = write_wal(
        dir,
        vec![request("cart", CPU, &frames, &[&[0, 1]], &[(5, 5, 0)])],
    );
    [linked_wal, plain]
}

#[test]
fn a_selection_reads_the_rows_linked_to_a_trace_or_a_span() {
    let dir = tempfile::tempdir().unwrap();
    let [linked_wal, plain] = linked_wals(dir.path());
    let all = Selection::new(everything());
    let sealed_set = vec![
        sealed(dir.path(), &linked_wal, "linked"),
        sealed(dir.path(), &plain, "plain"),
    ];
    let tails = vec![tail(&linked_wal, "linked"), tail(&plain, "plain")];
    for sources in [sealed_set, tails] {
        let opened = opened(sources);
        let read = |selection: Selection| {
            let data = cpu(&opened, &selection);
            assert_eq!(data.status, QueryStatus::Complete);
            (data.rows, data.total)
        };
        assert_eq!(read(all.clone()), (5, 105));
        // A trace: every sample of its spans.
        assert_eq!(read(all.clone().trace_ids(vec![trace_id(1)])), (2, 30));
        assert_eq!(read(all.clone().trace_ids(vec![trace_id(2)])), (1, 30));
        // Several ids OR.
        assert_eq!(
            read(all.clone().trace_ids(vec![trace_id(1), trace_id(2)])),
            (3, 60)
        );
        // A span: only its samples.
        assert_eq!(read(all.clone().span_ids(vec![span_id(2)])), (1, 20));
        assert_eq!(
            read(all.clone().span_ids(vec![span_id(1), span_id(3)])),
            (2, 40)
        );
        // Both, and with a field condition and a window: all AND.
        assert_eq!(
            read(
                all.clone()
                    .trace_ids(vec![trace_id(1)])
                    .span_ids(vec![span_id(2)])
            ),
            (1, 20)
        );
        assert_eq!(
            read(
                all.clone()
                    .trace_ids(vec![trace_id(1)])
                    .span_ids(vec![span_id(3)])
            ),
            (0, 0)
        );
        assert_eq!(
            read(
                all.clone()
                    .trace_ids(vec![trace_id(1)])
                    .conditions(vec![condition(SERVICE, Op::Eq, &["cart"])])
            ),
            (0, 0)
        );
        assert_eq!(
            read(Selection::new(window(2, 200)).trace_ids(vec![trace_id(1)])),
            (1, 20)
        );
        // An id nothing links to, and the unset id (which is "no link",
        // never a match for the unlinked rows).
        assert_eq!(read(all.clone().trace_ids(vec![trace_id(9)])), (0, 0));
        assert_eq!(
            read(all.clone().trace_ids(vec![sfst::TraceId::UNSET])),
            (0, 0)
        );
        assert_eq!(
            read(all.clone().span_ids(vec![sfst::SpanId::UNSET])),
            (0, 0)
        );

        // The view's types follow the links too.
        let cancel = CancellationToken::new();
        let linked_view = view(
            &opened,
            &all.clone().span_ids(vec![span_id(3)]),
            None,
            None,
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap();
        assert_eq!(
            linked_view.types,
            vec![ProfileType {
                name: "cpu".into(),
                unit: "nanoseconds".into(),
                rows: 1,
                total: 30,
            }]
        );
    }

    // A file with no linked sample carries no id column: it holds no
    // row of a linked selection, and is not a failed source.
    let alone = opened(vec![sealed(dir.path(), &plain, "alone")]);
    let data = cpu(&alone, &all.clone().trace_ids(vec![trace_id(1)]));
    assert_eq!((data.rows, data.status), (0, QueryStatus::Complete));
    let data = cpu(&alone, &all.clone().span_ids(vec![span_id(1)]));
    assert_eq!((data.rows, data.status), (0, QueryStatus::Complete));

    assert!(matches!(
        all.clone().trace_ids(Vec::new()).validate(),
        Err(ProfilesRequestError::NoIds)
    ));
}

#[test]
fn suggestions_follow_the_selection() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let ask = |selection: Selection, profile_type: Option<&str>, key: Option<&str>| {
        let data = suggest(
            &opened,
            &SuggestQuery {
                selection,
                profile_type: profile_type.map(String::from),
                key: key.map(String::from),
                term: None,
                max_items: 100,
            },
            &cancel,
        )
        .unwrap();
        assert_eq!(data.status, QueryStatus::Complete);
        data.items
    };
    let values = |items: &[(&str, u64)]| {
        Suggestions::Values(
            items
                .iter()
                .map(|&(value, rows)| SuggestedValue {
                    value: value.into(),
                    rows,
                })
                .collect(),
        )
    };
    let all = Selection::new(everything());
    let of = |service: &str| {
        all.clone()
            .conditions(vec![condition(SERVICE, Op::Eq, &[service])])
    };

    // The profile type narrows the rows counted.
    assert_eq!(
        ask(all.clone(), Some("cpu"), Some(SERVICE)),
        values(&[("checkout", 3), ("cart", 2), ("checkout-canary", 2)])
    );
    assert_eq!(
        ask(all.clone(), Some("alloc_space"), Some(SERVICE)),
        values(&[("checkout", 1)])
    );
    // So do the conditions on other keys.
    assert_eq!(
        ask(of("checkout"), None, Some(PROFILE_TYPE_FIELD)),
        values(&[("cpu", 3), ("alloc_space", 1)])
    );
    assert_eq!(
        ask(of("cart"), None, Some(PROFILE_UNIT_FIELD)),
        values(&[("nanoseconds", 2)])
    );
    // And the window, together with them.
    let late = Selection::new(window(60, 200)).conditions(vec![condition(
        SERVICE,
        Op::Contains,
        &["check"],
    )]);
    assert_eq!(
        ask(late, Some("cpu"), Some(PROFILE_UNIT_FIELD)),
        values(&[("nanoseconds", 2)])
    );
    // The conditions on the suggested key itself are left out, so the
    // other values stay listed; the profile type likewise for its field.
    assert_eq!(
        ask(of("cart"), Some("cpu"), Some(SERVICE)),
        values(&[("checkout", 3), ("cart", 2), ("checkout-canary", 2)])
    );
    assert_eq!(
        ask(
            of("checkout"),
            Some("alloc_space"),
            Some(PROFILE_TYPE_FIELD)
        ),
        values(&[("cpu", 3), ("alloc_space", 1)])
    );
    // A selection of nothing suggests nothing.
    assert_eq!(
        ask(of("nobody"), None, Some(PROFILE_TYPE_FIELD)),
        values(&[])
    );
    assert_eq!(ask(all.clone(), Some("wall"), Some(SERVICE)), values(&[]));

    // Keys: of the files holding a selected row.
    let Suggestions::Keys(keys) = ask(of("cart"), Some("cpu"), None) else {
        panic!("keys were asked for");
    };
    assert!(keys.iter().any(|k| k == SERVICE));
    assert_eq!(ask(of("nobody"), None, None), Suggestions::Keys(Vec::new()));
    assert_eq!(
        ask(all.clone(), Some("wall"), None),
        Suggestions::Keys(Vec::new())
    );

    let bad = suggest(
        &opened,
        &SuggestQuery {
            profile_type: Some(String::new()),
            ..suggest_query(everything(), None, None, 10)
        },
        &cancel,
    );
    assert!(matches!(bad, Err(ProfilesRequestError::EmptyProfileType)));
}

#[test]
fn suggestions_follow_the_linked_spans() {
    let dir = tempfile::tempdir().unwrap();
    let [linked_wal, plain] = linked_wals(dir.path());
    let opened = opened(vec![
        sealed(dir.path(), &linked_wal, "linked"),
        tail(&plain, "plain"),
    ]);
    let data = suggest(
        &opened,
        &SuggestQuery {
            selection: Selection::new(everything()).trace_ids(vec![trace_id(1)]),
            profile_type: None,
            key: Some(SERVICE.into()),
            term: None,
            max_items: 10,
        },
        &CancellationToken::new(),
    )
    .unwrap();
    assert_eq!(data.status, QueryStatus::Complete);
    assert_eq!(
        data.items,
        Suggestions::Values(vec![SuggestedValue {
            value: "checkout".into(),
            rows: 2,
        }])
    );
}

#[test]
fn the_stored_types_are_those_of_every_opened_source() {
    let dir = tempfile::tempdir().unwrap();
    let cancel = CancellationToken::new();
    let stored = stored_types(&opened(world(dir.path())), &cancel);
    assert_eq!(stored.status, QueryStatus::Complete);
    assert_eq!(
        stored.types,
        vec![
            StoredType {
                name: "cpu".into(),
                unit: "nanoseconds".into(),
                rows: 7,
            },
            StoredType {
                name: "alloc_space".into(),
                unit: "bytes".into(),
                rows: 1,
            },
        ]
    );

    let cancelled = CancellationToken::new();
    cancelled.cancel();
    let stored = stored_types(&opened(world(dir.path())), &cancelled);
    assert!(stored.types.is_empty());
    assert_eq!(
        stored.status,
        QueryStatus::Partial([PartialReason::Cancelled].into())
    );
}

#[test]
fn a_high_cardinality_field_is_counted_only_for_a_narrowed_selection() {
    let dir = tempfile::tempdir().unwrap();
    // 1010 services in one file, past the cardinality the index counts
    // per value; the last 10 send another profile type.
    let names: Vec<String> = (0..1010).map(|i| format!("svc-{i:04}")).collect();
    let requests = names
        .iter()
        .enumerate()
        .map(|(i, name)| {
            let profile = if i < 1000 { CPU } else { ALLOC };
            request(name, profile, &[("main", "native")], &[&[0]], &[(1, 1, 0)])
        })
        .collect();
    let wal = write_wal(dir.path(), requests);
    let opened = opened(vec![sealed(dir.path(), &wal, "many")]);
    let ask = |profile_type: Option<&str>| {
        let data = suggest(
            &opened,
            &SuggestQuery {
                profile_type: profile_type.map(String::from),
                ..suggest_query(everything(), Some(SERVICE), None, 200)
            },
            &CancellationToken::new(),
        )
        .unwrap();
        assert_eq!(data.status, QueryStatus::Complete);
        let Suggestions::Values(values) = data.items else {
            panic!("values were asked for");
        };
        (values, data.truncated)
    };

    // The whole window: the values of the file, uncounted, up to the
    // items bound.
    let (listed, truncated) = ask(None);
    assert_eq!((listed.len(), truncated), (200, true));
    assert!(listed.iter().all(|v| v.rows == 0));
    // Narrowed: the selected rows are read and counted.
    let (counted, truncated) = ask(Some("alloc_space"));
    assert!(!truncated);
    assert_eq!(
        counted,
        names[1000..]
            .iter()
            .map(|name| SuggestedValue {
                value: name.clone(),
                rows: 1,
            })
            .collect::<Vec<_>>()
    );
}

/// The groups of an aggregate as `(value, total, rows, series)`, by
/// value, checked against the aggregate: they sum to its total and rows,
/// and per bucket to its timeline.
fn group_rows(data: &Aggregate) -> Vec<(String, i64, u64, Vec<i64>)> {
    let groups = data.groups.as_ref().expect("the aggregation grouped");
    let sums = || groups.by_value.values().chain([&groups.untracked]);
    assert_eq!(sums().map(|g| g.total).sum::<i64>(), data.total);
    assert_eq!(sums().map(|g| g.rows).sum::<u64>(), data.rows);
    let buckets = data.timeline.as_ref().map_or(0, Vec::len);
    let mut per_bucket = vec![0; buckets];
    for group in sums() {
        assert_eq!(group.timeline.len(), buckets);
        for (sum, value) in per_bucket.iter_mut().zip(&group.timeline) {
            *sum += value;
        }
    }
    assert_eq!(per_bucket, data.timeline.clone().unwrap_or_default());
    let mut rows: Vec<_> = groups
        .by_value
        .iter()
        .map(|(value, g)| (value.clone(), g.total, g.rows, g.timeline.clone()))
        .collect();
    rows.sort_unstable();
    rows
}

#[test]
fn the_groups_of_a_field_sum_to_the_total_and_to_the_timeline() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let grid = sfst::Grid::new(T0, 60 * NS, 3);
    let selection = Selection::new(window(0, 180));
    let row = |value: &str, total, rows, series: &[i64]| {
        (value.to_string(), total, rows, series.to_vec())
    };

    // The view groups the type it reads, in its one pass, and says the
    // same about everything else as the view that does not group.
    let seen = view_by(
        &opened,
        &selection,
        None,
        Some(SERVICE),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(seen.profile_type.as_deref(), Some("cpu"));
    assert_eq!(seen.aggregate.timeline, Some(vec![140, 5, 1]));
    assert_eq!(
        group_rows(&seen.aggregate),
        vec![
            row("cart", 10, 2, &[10, 0, 0]),
            row("checkout", 35, 3, &[30, 5, 0]),
            row("checkout-canary", 101, 2, &[100, 0, 1]),
        ]
    );
    let groups = seen.aggregate.groups.clone().unwrap();
    assert!(!groups.truncated);
    assert_eq!((groups.untracked.total, groups.untracked.rows), (0, 0));
    let plain = view(
        &opened,
        &selection,
        None,
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(plain.aggregate.groups, None);
    assert_eq!(plain.types, seen.types);
    assert_eq!(content(&plain.aggregate), content(&seen.aggregate));

    // The type asked for, of two in one file.
    let alloc = view_by(
        &opened,
        &selection,
        Some("alloc_space"),
        Some(SERVICE),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(
        group_rows(&alloc.aggregate),
        vec![row("checkout", 1000, 1, &[1000, 0, 0])]
    );

    // One type only (a baseline's read), under a condition, by another
    // field; and with no grid there is no series.
    let not_cart = selection
        .clone()
        .conditions(vec![condition(SERVICE, Op::Ne, &["cart"])]);
    let data = aggregate_by(
        &opened,
        &not_cart,
        "cpu",
        Some(PROFILE_UNIT_FIELD),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(
        group_rows(&data),
        vec![row("nanoseconds", 136, 5, &[130, 5, 1])]
    );
    let data = aggregate_by(
        &opened,
        &selection,
        "cpu",
        Some(SERVICE),
        None,
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(group_rows(&data)[0], row("cart", 10, 2, &[]));

    // A grid narrower than the window: the rows outside it are in their
    // group's total only, as they are in the aggregate's.
    let first_minute = sfst::Grid::new(T0, 30 * NS, 2);
    let data = aggregate_by(
        &opened,
        &selection,
        "cpu",
        Some(SERVICE),
        Some(first_minute),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    let groups = data.groups.as_ref().unwrap();
    assert_eq!(
        groups.by_value["checkout"],
        GroupSum {
            total: 35,
            rows: 3,
            timeline: vec![30, 0],
        }
    );

    // No row: grouped, and empty. An empty field is a request error.
    let data = aggregate_by(
        &opened,
        &selection,
        "wall",
        Some(SERVICE),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!(data.groups, Some(Groups::default()));
    assert!(matches!(
        aggregate_by(
            &opened,
            &selection,
            "cpu",
            Some(""),
            None,
            DEFAULT_LIMITS,
            &cancel
        ),
        Err(ProfilesRequestError::EmptyKey)
    ));
    assert!(matches!(
        view_by(
            &opened,
            &selection,
            None,
            Some(""),
            None,
            DEFAULT_LIMITS,
            &cancel
        ),
        Err(ProfilesRequestError::EmptyKey)
    ));
}

#[test]
fn rows_without_the_grouping_field_are_the_empty_group() {
    let dir = tempfile::tempdir().unwrap();
    // One file where some rows carry the service and some do not, and one
    // file that does not hold the field at all.
    let anonymous = |samples: &[(i64, i64, i32)]| {
        let mut request = request("", CPU, &[("main", "native")], &[&[0]], samples);
        request.resource_profiles[0].resource = None;
        request
    };
    let mixed = write_wal(
        dir.path(),
        vec![
            request(
                "checkout",
                CPU,
                &[("main", "native")],
                &[&[0]],
                &[(1, 10, 0)],
            ),
            anonymous(&[(2, 4, 0), (70, 1, 0)]),
        ],
    );
    let without = write_wal(dir.path(), vec![anonymous(&[(3, 2, 0)])]);
    let cancel = CancellationToken::new();
    let grid = sfst::Grid::new(T0, 60 * NS, 2);
    let selection = Selection::new(window(0, 120));
    let row = |value: &str, total, rows, series: &[i64]| {
        (value.to_string(), total, rows, series.to_vec())
    };
    // The same from sealed files and from tails.
    for sources in [
        vec![
            sealed(dir.path(), &mixed, "mixed"),
            sealed(dir.path(), &without, "without"),
        ],
        vec![tail(&mixed, "mixed-tail"), tail(&without, "without-tail")],
    ] {
        let opened = opened(sources);
        let data = aggregate_by(
            &opened,
            &selection,
            "cpu",
            Some(SERVICE),
            Some(grid),
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap();
        assert_eq!(data.status, QueryStatus::Complete);
        assert_eq!(
            group_rows(&data),
            vec![row("", 7, 3, &[6, 1]), row("checkout", 10, 1, &[10, 0])]
        );
        // A field no source holds: every row is the empty group.
        let data = aggregate_by(
            &opened,
            &selection,
            "cpu",
            Some("attributes.thread.name"),
            Some(grid),
            DEFAULT_LIMITS,
            &cancel,
        )
        .unwrap();
        assert_eq!(group_rows(&data), vec![row("", 17, 4, &[16, 1])]);
    }
}

#[test]
fn a_high_cardinality_grouping_field_is_read_row_by_row() {
    let dir = tempfile::tempdir().unwrap();
    // 1010 services in one file, past the cardinality the index keeps a
    // position set per value for; service i has the value i + 1.
    let names: Vec<String> = (0..1010).map(|i| format!("svc-{i:04}")).collect();
    let requests = names
        .iter()
        .enumerate()
        .map(|(i, name)| {
            request(
                name,
                CPU,
                &[("main", "native")],
                &[&[0]],
                &[(1, i as i64 + 1, 0)],
            )
        })
        .collect();
    let wal = write_wal(dir.path(), requests);
    let opened = opened(vec![sealed(dir.path(), &wal, "many")]);
    let cancel = CancellationToken::new();
    let grid = sfst::Grid::new(T0, 100 * NS, 2);
    let selection = Selection::new(everything());
    let current = aggregate_by(
        &opened,
        &selection,
        "cpu",
        Some(SERVICE),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    let rows = group_rows(&current);
    assert_eq!(rows.len(), 1010);
    assert_eq!(rows[0], ("svc-0000".to_string(), 1, 1, vec![1, 0]));
    assert_eq!(rows[1009], ("svc-1009".to_string(), 1010, 1, vec![1010, 0]));

    // The breakdown lists the largest and sums the rest; against a
    // baseline of the first ten services only.
    let first_ten = selection.clone().conditions(vec![condition(
        SERVICE,
        Op::Eq,
        &names[..10].iter().map(String::as_str).collect::<Vec<_>>(),
    )]);
    let baseline = aggregate_by(
        &opened,
        &first_ten,
        "cpu",
        Some(SERVICE),
        Some(grid),
        DEFAULT_LIMITS,
        &cancel,
    )
    .unwrap();
    assert_eq!((baseline.rows, baseline.total), (10, 55));
    let out = breakdown(
        current.groups.clone().unwrap(),
        baseline.groups.clone(),
        3,
        grid.num_buckets,
    );
    assert_eq!(out.values, vec!["svc-1009", "svc-1008", "svc-1007"]);
    assert_eq!(out.total, vec![1010, 1009, 1008]);
    assert_eq!(out.rows, vec![1, 1, 1]);
    assert_eq!(out.series[0], vec![1010, 0]);
    assert_eq!(out.baseline_total, Some(vec![0, 0, 0]));
    assert_eq!(out.other.count, 1007);
    assert_eq!(out.other.rows, 1007);
    assert_eq!(out.other.baseline_total, Some(55));
    assert!(!out.truncated);
    // The sums the frontend stacks: exact on both sides.
    assert_eq!(
        out.total.iter().sum::<i64>() + out.other.total,
        current.total
    );
    let timeline = current.timeline.as_ref().unwrap();
    for (bucket, &value) in timeline.iter().enumerate() {
        let listed: i64 = out.series.iter().map(|series| series[bucket]).sum();
        assert_eq!(listed + out.other.series[bucket], value);
    }
}

#[test]
fn the_group_read_counts_into_the_work_budget() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let cancel = CancellationToken::new();
    let selection = Selection::new(everything());
    // Room for every cpu row once (7), not twice.
    let limits = sfst::ScanLimits {
        rows: 7,
        ..DEFAULT_LIMITS
    };
    let plain = aggregate(&opened, &selection, "cpu", None, limits, &cancel).unwrap();
    assert_eq!(plain.status, QueryStatus::Complete);
    let grouped = aggregate_by(
        &opened,
        &selection,
        "cpu",
        Some(SERVICE),
        None,
        limits,
        &cancel,
    )
    .unwrap();
    assert_eq!(
        grouped.status,
        QueryStatus::Partial([PartialReason::WorkCeiling].into())
    );
    // Newest first: the tail's two rows and the next file's two, each
    // read twice, fit; and the groups still sum to what was read.
    assert_eq!((grouped.rows, grouped.total), (2, 101));
    assert_eq!(group_rows(&grouped).len(), 1);
}

#[test]
fn the_focus_of_an_engine_aggregate_cuts_at_the_function() {
    let dir = tempfile::tempdir().unwrap();
    let opened = opened(world(dir.path()));
    let data = cpu(&opened, &Selection::new(everything()));
    let native = |name| FocusTarget {
        name,
        kind: "native",
        file: None,
    };
    let focus = build_focus(&data, None, native("main"), 100);
    // `main` is in six of the seven rows' stacks (three distinct stacks)
    // and the leaf of none.
    assert_eq!(
        (focus.self_value, focus.total_value, focus.occurrences),
        (0, 145, 3)
    );
    let names = |tree: &sfsq::profiles::Tree| -> Vec<(String, i64, i64)> {
        (0..tree.len())
            .map(|i| {
                (
                    tree.names[tree.name[i] as usize].clone(),
                    tree.self_value[i],
                    tree.total_value[i],
                )
            })
            .collect()
    };
    let row = |name: &str, own, total| (name.to_string(), own, total);
    assert_eq!(
        names(&focus.callees),
        vec![
            row("main", 0, 145),
            row("work", 122, 122),
            row("read", 20, 20),
            row("gc", 3, 3),
        ]
    );
    // The outermost frame of every stack: no caller.
    assert_eq!(names(&focus.callers), vec![row("main", 145, 145)]);

    let focus = build_focus(&data, None, native("work"), 100);
    assert_eq!(
        (focus.self_value, focus.total_value, focus.occurrences),
        (122, 122, 1)
    );
    assert_eq!(names(&focus.callees), vec![row("work", 122, 122)]);
    assert_eq!(
        names(&focus.callers),
        vec![row("work", 0, 122), row("main", 122, 122)]
    );
}

/// The frames of a stack as `(name, kind, file)`, leaf first.
fn frames_with_files(aggregate: &Aggregate, id: u64) -> Vec<(String, String, String)> {
    aggregate
        .frames_of(id)
        .expect("the aggregate holds the stack")
        .map(|f| (f.name.to_string(), f.kind.to_string(), f.file.to_string()))
        .collect()
}

/// A WAL whose Python-like frames carry source files: `api`, cpu
/// `[work, main]` 100 @7s (no files: the stack the older files hold too),
/// `[run@a.py, main]` 30 @8s, `[run@b.py, main]` 8 @9s.
fn wal_with_files(dir: &Path) -> PathBuf {
    write_wal(
        dir,
        vec![with_files(
            request(
                "api",
                CPU,
                &[
                    ("work", "native"),
                    ("main", "native"),
                    ("run", "cpython"),
                    ("run", "cpython"),
                ],
                &[&[0, 1], &[2, 1], &[3, 1]],
                &[(7, 100, 0), (8, 30, 1), (9, 8, 2)],
            ),
            &[(2, "a.py"), (3, "b.py")],
        )],
    )
}

fn run_main(file: &str) -> u64 {
    ng_flatten::stack_id_with_files([("run", "cpython", file), ("main", "native", "")].into_iter())
}

#[test]
fn the_source_file_of_a_function_is_stored_and_tells_two_functions_apart() {
    let dir = tempfile::tempdir().unwrap();
    let wal = wal_with_files(dir.path());
    let sfst_path = dir.path().join("api.sfst");
    ng_index::index_profiles_file(&wal, &sfst_path, &ng_index::Metrics::new()).unwrap();
    let bytes = std::fs::read(&sfst_path).unwrap();
    assert!(sfst::IndexReader::open(&bytes).unwrap().has_frame_sources());

    // Sealed and as a tail: the same answer.
    for source in [sealed_at(&sfst_path, "api"), tail(&wal, "api-tail")] {
        let opened = opened(vec![source]);
        let data = cpu(&opened, &Selection::new(everything()));
        assert_eq!((data.rows, data.total), (3, 138));
        assert_eq!(
            data.by_stack,
            HashMap::from([
                (work_main(), 100),
                (run_main("a.py"), 30),
                (run_main("b.py"), 8)
            ])
        );
        let frame = |name: &str, kind: &str, file: &str| {
            (name.to_string(), kind.to_string(), file.to_string())
        };
        assert_eq!(
            frames_with_files(&data, run_main("a.py")),
            vec![frame("run", "cpython", "a.py"), frame("main", "native", "")]
        );
        assert_eq!(
            frames_with_files(&data, run_main("b.py")),
            vec![frame("run", "cpython", "b.py"), frame("main", "native", "")]
        );
        // A stack without files has the id and the frames it always had.
        assert_eq!(
            frames_with_files(&data, work_main()),
            vec![frame("work", "native", ""), frame("main", "native", "")]
        );

        let (tree, top) = build_tree(&data, None, 100, 100);
        let files = tree.file.as_ref().expect("a file column");
        let nodes: Vec<(&str, &str, i64)> = (0..tree.len())
            .map(|i| {
                (
                    tree.names[tree.name[i] as usize].as_str(),
                    tree.names[files[i] as usize].as_str(),
                    tree.total_value[i],
                )
            })
            .collect();
        assert_eq!(
            nodes,
            [
                ("all", "", 138),
                ("main", "", 138),
                ("work", "", 100),
                ("run", "a.py", 30),
                ("run", "b.py", 8),
            ]
        );
        assert_eq!(top.len(), 4);
        assert!(top.file.is_some());
    }
}

/// Files of the code before source files were stored, read by this code:
/// a sealed file without the `PSRC` chunk, and a WAL of payload format 4
/// both as a tail and indexed now.
#[test]
fn files_written_before_source_files_were_stored_still_answer() {
    let dir = tempfile::tempdir().unwrap();
    let old_wal = v4_file(V4_CHECKOUT_WAL);
    let old_sfst = v4_file("cart.sfst");
    assert_eq!(
        wal::Reader::open(&old_wal).unwrap().header().payload_format,
        ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT_V4
    );
    let bytes = std::fs::read(&old_sfst).unwrap();
    let reader = sfst::IndexReader::open(&bytes).unwrap();
    assert!(reader.has_stack_dictionary() && !reader.has_frame_sources());

    let as_tail = vec![
        sealed_at(&old_sfst, "cart"),
        tail(&old_wal, "checkout-tail"),
    ];
    let indexed_now = vec![
        sealed_at(&old_sfst, "cart"),
        sealed(dir.path(), &old_wal, "checkout"),
    ];
    for sources in [as_tail, indexed_now] {
        let opened = opened(sources);
        let data = cpu(&opened, &Selection::new(everything()));
        assert_eq!(data.status, QueryStatus::Complete);
        // What `world_wals` says of `checkout` and `cart`.
        assert_eq!((data.rows, data.total), (5, 45));
        assert_eq!(
            data.by_stack,
            HashMap::from([(work_main(), 22), (read_main(), 20), (gc_main(), 3)])
        );
        assert_eq!(
            frames(&data, work_main()),
            pairs(&[("work", "native"), ("main", "native")])
        );
        assert_eq!(
            frames(&data, gc_main()),
            pairs(&[("gc", "jvm"), ("main", "native")])
        );
        assert!(data.frames.iter().all(|f| f.file.is_empty()));
        // And the answer has the shape it had: no file column.
        let (tree, top) = build_tree(&data, None, 100, 100);
        assert_eq!((&tree.file, &top.file), (&None, &None));
        assert_eq!(tree.total_value[0], 45);

        let alloc = aggregate(
            &opened,
            &Selection::new(everything()),
            "alloc_space",
            None,
            DEFAULT_LIMITS,
            &CancellationToken::new(),
        )
        .unwrap();
        assert_eq!((alloc.rows, alloc.total), (1, 1000));
    }

    // The old WAL indexed now is the file the old code sealed from it:
    // frames without a file add no chunk.
    let now = dir.path().join("now.sfst");
    ng_index::index_profiles_file(&old_wal, &now, &ng_index::Metrics::new()).unwrap();
    let bytes = std::fs::read(&now).unwrap();
    assert!(!sfst::IndexReader::open(&bytes).unwrap().has_frame_sources());
}

/// One query over files written before source files were stored and
/// files written since: the stacks without files merge by id as before,
/// and the functions with a file stand beside them.
#[test]
fn old_and_new_files_answer_one_query() {
    let dir = tempfile::tempdir().unwrap();
    let new_wal = wal_with_files(dir.path());
    let old = [
        sealed_at(&v4_file("cart.sfst"), "cart"),
        tail(&v4_file(V4_CHECKOUT_WAL), "checkout-tail"),
    ];
    // The newer file first and last: the answer does not depend on which
    // file names a shared stack.
    let orders = [
        vec![
            sealed(dir.path(), &new_wal, "api"),
            old[0].clone(),
            old[1].clone(),
        ],
        vec![old[1].clone(), old[0].clone(), tail(&new_wal, "api-tail")],
    ];
    for sources in orders {
        let opened = opened(sources);
        let data = cpu(&opened, &Selection::new(everything()));
        assert_eq!(data.status, QueryStatus::Complete);
        assert_eq!((data.rows, data.total), (8, 183));
        assert_eq!(
            data.by_stack,
            HashMap::from([
                (work_main(), 122),
                (read_main(), 20),
                (gc_main(), 3),
                (run_main("a.py"), 30),
                (run_main("b.py"), 8),
            ])
        );
        let (tree, top) = build_tree(&data, None, 100, 100);
        let files = top.file.as_ref().expect("a file column");
        let functions: Vec<(&str, &str, i64, i64)> = (0..top.len())
            .map(|i| {
                (
                    tree.names[top.name[i] as usize].as_str(),
                    tree.names[files[i] as usize].as_str(),
                    top.self_value[i],
                    top.total_value[i],
                )
            })
            .collect();
        assert_eq!(
            functions,
            [
                ("work", "", 122, 122),
                ("run", "a.py", 30, 30),
                ("read", "", 20, 20),
                ("run", "b.py", 8, 8),
                ("gc", "", 3, 3),
                ("main", "", 0, 183),
            ]
        );
        let focus = build_focus(
            &data,
            None,
            FocusTarget {
                name: "run",
                kind: "cpython",
                file: None,
            },
            100,
        );
        assert_eq!(
            (focus.self_value, focus.total_value, focus.occurrences),
            (38, 38, 2)
        );
    }
}
