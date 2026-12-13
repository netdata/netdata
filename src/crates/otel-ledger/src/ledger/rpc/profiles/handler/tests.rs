//! The `otel-profiles` Function handler pinned end to end through
//! `on_call`: the view over sealed files and a live WAL (chunk and
//! tail), the profile type's selection and default, conditions, the
//! samples linked to a trace or a span, the comparison, the top
//! functions, the breakdown by a field, the focus on a function, the
//! source file of each function,
//! suggestions of a selection, the stored profile types, the node budget, an empty window, tenant scoping, admission, and the
//! transport status boundary (400s).
//!
//! Fixtures are real profiles: OTLP requests written into real WALs or
//! indexed by the production indexing, installed through the `fixtures`
//! module into fresh registries over throwaway dirs. What the lower
//! layers already pin is not re-tested here: wire shapes in
//! `wire/tests.rs`, engine semantics in the `sfsq` profiles suite
//! (`sfsq/tests/profiles.rs`) and its tree unit tests, source capture in
//! the traces `sources/tests.rs`.
use super::*;
use crate::ledger::rpc::profiles::fixtures::{
    install_sealed, install_wal, linked, profile_req, with_sources,
};
use crate::ledger::rpc::profiles::wire::MAX_FUNCTIONS_DEFAULT;
use crate::ledger::rpc::traces::fixtures::make_registries;
use otel_bridge::function::ProgressState;
use serde_json::{Value, json};

/// The start of the world, unix seconds: a multiple of every bucket
/// width the tests' windows pick, so no window is snapped.
const T0: u32 = 1_700_000_100;
const SERVICE: &str = "resource.attributes.service.name";
const CPU: (&str, &str) = ("cpu", "nanoseconds");
const ALLOC: (&str, &str) = ("alloc_space", "bytes");

fn make_handler_over(registries: Arc<RwLock<TenantRegistries>>) -> OtelProfilesHandler {
    // min_entries 2: the live WAL's first frame (two samples) is a real
    // chunk and its second (one sample) the tail, so the tests cross
    // both paths.
    OtelProfilesHandler::new(
        registries,
        Arc::new(ChunkCache::new(64 * 1024 * 1024)),
        Arc::new(WalPrefixes::new(2)),
        None,
    )
}

/// The world, under `tenant`:
///
/// - sealed 1, `checkout`: cpu `[work, main]` 10 @1s and 5 @61s,
///   `[read, main]` 20 @2s; alloc_space `[work, main]` 1000 @3s.
/// - sealed 2, `cart`: cpu `[work, main]` 7 @4s, `[gc, main]` 3 @5s.
/// - live WAL 3, `checkout-canary`: cpu `[work, main]` 60 @6s and 40 @7s
///   (a chunk), `[idle]` 1 @120s (the tail).
///
/// cpu: 8 rows, 146 in total.
async fn install_world(registries: &Arc<RwLock<TenantRegistries>>, tenant: &str) {
    install_sealed(
        registries,
        tenant,
        1,
        vec![
            profile_req(
                "checkout",
                CPU,
                &[("work", "native"), ("main", "native"), ("read", "kernel")],
                &[&[0, 1], &[2, 1]],
                &[(T0 + 1, 10, 0), (T0 + 2, 20, 1), (T0 + 61, 5, 0)],
            ),
            profile_req(
                "checkout",
                ALLOC,
                &[("work", "native"), ("main", "native")],
                &[&[0, 1]],
                &[(T0 + 3, 1000, 0)],
            ),
        ],
    )
    .await;
    install_sealed(
        registries,
        tenant,
        2,
        vec![profile_req(
            "cart",
            CPU,
            &[("main", "native"), ("gc", "jvm"), ("work", "native")],
            &[&[2, 0], &[1, 0]],
            &[(T0 + 4, 7, 0), (T0 + 5, 3, 1)],
        )],
    )
    .await;
    install_wal(
        registries,
        tenant,
        3,
        vec![
            profile_req(
                "checkout-canary",
                CPU,
                &[("work", "native"), ("main", "native")],
                &[&[0, 1]],
                &[(T0 + 6, 60, 0), (T0 + 7, 40, 0)],
            ),
            profile_req(
                "checkout-canary",
                CPU,
                &[("idle", "kernel")],
                &[&[0]],
                &[(T0 + 120, 1, 0)],
            ),
        ],
    )
    .await;
}

async fn world_handler() -> OtelProfilesHandler {
    let registries = make_registries();
    install_world(&registries, "default").await;
    make_handler_over(registries)
}

fn make_ctx() -> FunctionCallContext {
    FunctionCallContext::new(
        "tx-test".to_string(),
        ProgressState::new(),
        CancellationToken::new(),
    )
}

async fn call_on(h: &OtelProfilesHandler, v: Value) -> netdata_plugin_error::Result<Value> {
    let req: OtelProfilesRequest = serde_json::from_value(v).unwrap();
    let response = h.on_call(make_ctx(), req).await?;
    Ok(serde_json::to_value(&response).unwrap())
}

/// The world's 15-minute window with `extra` top-level fields; `data`
/// of the answer.
async fn view_of(h: &OtelProfilesHandler, extra: Value) -> Value {
    let mut body = json!({"after": T0, "before": T0 + 900});
    body.as_object_mut()
        .unwrap()
        .extend(extra.as_object().unwrap().clone());
    let v = call_on(h, body.clone())
        .await
        .unwrap_or_else(|e| panic!("{body}: {e}"));
    assert_eq!(v["status"], 200);
    assert_eq!(v["type"], "profiles");
    v["data"].clone()
}

/// Each tree node as `path:kind self/total`, with ` | baseline
/// self/total` when the tree carries a baseline; in output order.
fn tree_rows(tree: &Value) -> Vec<String> {
    let names = tree["names"].as_array().unwrap();
    let column = |key: &str| tree[key].as_array().cloned();
    let (name, kind, parent) = (
        column("name").unwrap(),
        column("kind").unwrap(),
        column("parent").unwrap(),
    );
    let (own, total) = (column("self").unwrap(), column("total").unwrap());
    let baseline = column("baseline_self").zip(column("baseline_total"));
    let mut paths: Vec<String> = Vec::new();
    (0..name.len())
        .map(|i| {
            let text = |index: &Value| names[index.as_u64().unwrap() as usize].as_str().unwrap();
            let path = match parent[i].as_i64().unwrap() {
                -1 => text(&name[i]).to_string(),
                p => {
                    assert!((p as usize) < i, "parents come first");
                    format!("{}/{}", paths[p as usize], text(&name[i]))
                }
            };
            paths.push(path.clone());
            let mut row = format!("{path}:{} {}/{}", text(&kind[i]), own[i], total[i]);
            if let Some((own, total)) = &baseline {
                row += &format!(" | {}/{}", own[i], total[i]);
            }
            row
        })
        .collect()
}

fn condition(op: &str, values: &[&str]) -> Value {
    json!([{"key": SERVICE, "op": op, "values": values}])
}

/// The top functions as `name:kind self/total`, with ` | baseline
/// self/total` when they carry a baseline; in output order. `name` and
/// `kind` index the tree's string table.
fn function_rows(data: &Value) -> Vec<String> {
    let names = data["tree"]["names"].as_array().unwrap();
    let top = &data["top_functions"];
    let column = |key: &str| top[key].as_array().cloned();
    let (name, kind) = (column("name").unwrap(), column("kind").unwrap());
    let (own, total) = (column("self").unwrap(), column("total").unwrap());
    let baseline = column("baseline_self").zip(column("baseline_total"));
    (0..name.len())
        .map(|i| {
            let text = |index: &Value| names[index.as_u64().unwrap() as usize].as_str().unwrap();
            let mut row = format!(
                "{}:{} {}/{}",
                text(&name[i]),
                text(&kind[i]),
                own[i],
                total[i]
            );
            if let Some((own, total)) = &baseline {
                row += &format!(" | {}/{}", own[i], total[i]);
            }
            row
        })
        .collect()
}

#[tokio::test]
async fn info_returns_the_descriptor() {
    let v = call_on(&make_handler_over(make_registries()), json!({"info": {}}))
        .await
        .unwrap();
    // Nothing stored: no profile type, and that is the whole answer.
    assert_eq!(v["profile_types"], json!([]));
    assert_eq!(v["query_status"], json!({"complete": true}));
    assert_eq!(v["mode"], "info");
    assert_eq!(v["status"], 200);
    assert_eq!(v["type"], "profiles");
    assert_eq!(v["has_history"], true);
    assert_eq!(v["v"], 3);
    assert_eq!(
        v["accepted_params"],
        json!([
            "info",
            "suggest",
            "diff",
            "tenant",
            "after",
            "before",
            "conditions",
            "profile_type",
            "max_nodes",
            "max_functions",
            "group_by",
            "max_groups",
            "focus"
        ])
    );
}

/// `info` lists the profile types of everything stored — sealed files
/// and the live WAL's chunk and tail — for the tenant asked.
#[tokio::test]
async fn info_lists_the_stored_profile_types() {
    let registries = make_registries();
    install_world(&registries, "default").await;
    install_sealed(
        &registries,
        "acme",
        4,
        vec![profile_req(
            "billing",
            ("wall", "nanoseconds"),
            &[("main", "native")],
            &[&[0]],
            &[(T0 + 1, 9, 0)],
        )],
    )
    .await;
    let h = make_handler_over(registries);
    let v = call_on(&h, json!({"info": {}})).await.unwrap();
    assert_eq!(v["mode"], "info");
    assert_eq!(
        v["profile_types"],
        json!([
            {"name": "cpu", "unit": "nanoseconds", "rows": 8},
            {"name": "alloc_space", "unit": "bytes", "rows": 1},
        ])
    );
    assert_eq!(v["query_status"], json!({"complete": true}));
    let v = call_on(&h, json!({"info": {}, "tenant": "acme"}))
        .await
        .unwrap();
    assert_eq!(
        v["profile_types"],
        json!([{"name": "wall", "unit": "nanoseconds", "rows": 1}])
    );
}

/// The default view: the type with the most rows, its tree, its
/// timeline, over two sealed files and the live WAL's chunk and tail.
#[tokio::test]
async fn the_default_view_merges_sealed_files_and_the_live_wal() {
    let h = world_handler().await;
    let v = call_on(&h, json!({"after": T0, "before": T0 + 900}))
        .await
        .unwrap();

    let mut timeline = vec![0; 60];
    timeline[0] = 140; // 1..7 s
    timeline[4] = 5; // 61 s
    timeline[8] = 1; // 120 s
    assert_eq!(
        v,
        json!({
            "status": 200,
            "type": "profiles",
            "data": {
                "profile_type": "cpu",
                "unit": "nanoseconds",
                "profile_types": [
                    {"name": "cpu", "unit": "nanoseconds", "rows": 8, "total": 146},
                    {"name": "alloc_space", "unit": "bytes", "rows": 1, "total": 1000},
                ],
                "window": {"after": T0, "before": T0 + 900},
                "total": 146,
                "rows": 8,
                "tree": {
                    "names": [
                        "all", "", "main", "native", "work", "read", "kernel", "gc", "jvm",
                        "idle"
                    ],
                    "name": [0, 2, 4, 5, 7, 9],
                    "kind": [1, 3, 3, 6, 8, 6],
                    "parent": [-1, 0, 1, 1, 1, 0],
                    "self": [0, 0, 122, 20, 3, 1],
                    "total": [146, 145, 122, 20, 3, 1],
                },
                // By self; `main` is the leaf of no stack.
                "top_functions": {
                    "name": [4, 5, 7, 9, 2],
                    "kind": [3, 6, 8, 6, 3],
                    "self": [122, 20, 3, 1, 0],
                    "total": [122, 20, 3, 1, 145],
                },
                "timeline": {
                    "bucket_start_s": T0,
                    "bucket_width_s": 15,
                    "values": timeline,
                },
                "status": {"complete": true},
            }
        })
    );
    // The acceptance numbers, said once: root total = total = the sum of
    // the timeline.
    let data = &v["data"];
    let sum: i64 = data["timeline"]["values"]
        .as_array()
        .unwrap()
        .iter()
        .map(|n| n.as_i64().unwrap())
        .sum();
    assert_eq!(data["tree"]["total"][0], data["total"]);
    assert_eq!(json!(sum), data["total"]);
    // A request without `group_by` and `focus` answers without their
    // keys: the whole-answer comparison above is the answer of before.
    let mut keys: Vec<&String> = data.as_object().unwrap().keys().collect();
    keys.sort_unstable();
    assert_eq!(
        keys,
        [
            "profile_type",
            "profile_types",
            "rows",
            "status",
            "timeline",
            "top_functions",
            "total",
            "tree",
            "unit",
            "window"
        ]
    );
}

/// The `groups` of an answer as `value total/rows` (` | baseline` with
/// one), then `other`, checked against the answer: every series is as
/// long as the timeline, and the groups with `other` sum to the total,
/// the rows and the timeline bucket by bucket.
fn group_rows(data: &Value) -> Vec<String> {
    let groups = &data["groups"];
    let numbers = |v: &Value| -> Vec<i64> {
        let array = v.as_array().expect("an array");
        array.iter().map(|n| n.as_i64().unwrap()).collect()
    };
    let values = groups["values"].as_array().unwrap();
    let (total, rows) = (numbers(&groups["total"]), numbers(&groups["rows"]));
    let series = groups["series"].as_array().unwrap();
    let other = &groups["other"];
    assert_eq!(
        [total.len(), rows.len(), series.len()],
        [values.len(); 3],
        "one entry per group"
    );
    let timeline = numbers(&data["timeline"]["values"]);
    let mut stacked = numbers(&other["series"]);
    assert_eq!(stacked.len(), timeline.len());
    for one in series {
        let one = numbers(one);
        assert_eq!(one.len(), timeline.len());
        for (sum, value) in stacked.iter_mut().zip(one) {
            *sum += value;
        }
    }
    assert_eq!(stacked, timeline, "the series stack to the timeline");
    assert_eq!(
        json!(total.iter().sum::<i64>() + other["total"].as_i64().unwrap()),
        data["total"]
    );
    assert_eq!(
        json!(rows.iter().sum::<i64>() + other["rows"].as_i64().unwrap()),
        data["rows"]
    );
    let baseline = groups.get("baseline_total").map(numbers);
    if let Some(baseline) = &baseline {
        assert_eq!(baseline.len(), values.len());
        assert_eq!(
            json!(baseline.iter().sum::<i64>() + other["baseline_total"].as_i64().unwrap()),
            data["baseline"]["total"]
        );
    } else {
        assert!(other.get("baseline_total").is_none());
    }
    let mut out: Vec<String> = (0..values.len())
        .map(|i| {
            let mut row = format!("{} {}/{}", values[i].as_str().unwrap(), total[i], rows[i]);
            if let Some(baseline) = &baseline {
                row += &format!(" | {}", baseline[i]);
            }
            row
        })
        .collect();
    let mut row = format!(
        "other {}/{} of {}",
        other["total"], other["rows"], other["count"]
    );
    if baseline.is_some() {
        row += &format!(" | {}", other["baseline_total"]);
    }
    out.push(row);
    out
}

/// `group_by` breaks the answered type down by a field, in the same
/// answer, and changes nothing else of it.
#[tokio::test]
async fn group_by_breaks_the_view_down_by_a_field() {
    let h = world_handler().await;
    let plain = view_of(&h, json!({})).await;
    let mut data = view_of(&h, json!({"group_by": SERVICE})).await;
    assert_eq!(
        group_rows(&data),
        vec![
            "checkout-canary 101/3",
            "checkout 35/3",
            "cart 10/2",
            "other 0/0 of 0",
        ]
    );
    let mut canary = vec![0; 60];
    canary[0] = 100; // 6 s and 7 s
    canary[8] = 1; // 120 s
    assert_eq!(data["groups"]["key"], SERVICE);
    assert_eq!(data["groups"]["series"][0], json!(canary));
    assert_eq!(data["groups"]["truncated"], false);
    assert!(data["groups"].get("baseline_total").is_none());
    // The rest of the answer is the plain view's.
    data.as_object_mut().unwrap().remove("groups");
    assert_eq!(data, plain);

    // The cut: the largest listed, the rest in `other`.
    let data = view_of(&h, json!({"group_by": SERVICE, "max_groups": 1})).await;
    assert_eq!(
        group_rows(&data),
        vec!["checkout-canary 101/3", "other 45/5 of 2"]
    );
    let mut other = vec![0; 60];
    other[0] = 40; // checkout 30, cart 10
    other[4] = 5; // checkout @61 s
    assert_eq!(data["groups"]["other"]["series"], json!(other));
    // Held to its range: zero lists one.
    let data = view_of(&h, json!({"group_by": SERVICE, "max_groups": 0})).await;
    assert_eq!(group_rows(&data).len(), 2);

    // Of the type asked for, under the conditions.
    let data = view_of(
        &h,
        json!({"group_by": SERVICE, "profile_type": "alloc_space"}),
    )
    .await;
    assert_eq!(group_rows(&data), vec!["checkout 1000/1", "other 0/0 of 0"]);
    let data = view_of(
        &h,
        json!({"group_by": "profile.unit", "conditions": condition("!=", &["cart"])}),
    )
    .await;
    assert_eq!(
        group_rows(&data),
        vec!["nanoseconds 136/6", "other 0/0 of 0"]
    );

    // A field no sample carries: every sample is the empty group.
    let data = view_of(&h, json!({"group_by": "attributes.thread.name"})).await;
    assert_eq!(group_rows(&data), vec![" 146/8", "other 0/0 of 0"]);
    assert_eq!(data["groups"]["values"], json!([""]));

    // An empty window: no group, a zero `other` of the timeline's length.
    let data = call_on(
        &h,
        json!({"after": T0 + 3600, "before": T0 + 4500, "group_by": SERVICE}),
    )
    .await
    .unwrap()["data"]
        .clone();
    assert_eq!(group_rows(&data), vec!["other 0/0 of 0"]);
}

/// With `diff`, each listed group carries its baseline total, and the
/// cut ranks by the larger side.
#[tokio::test]
async fn group_by_follows_the_diff() {
    let h = world_handler().await;
    // The comparison side is everything but `cart`; the baseline is
    // everything but the canary.
    let body = |max_groups: u64| {
        json!({
            "group_by": SERVICE,
            "max_groups": max_groups,
            "conditions": condition("!=", &["cart"]),
            "diff": {"conditions": condition("!=", &["checkout-canary"])},
        })
    };
    let data = view_of(&h, body(10)).await;
    assert_eq!(data["total"], 136);
    assert_eq!(data["baseline"]["total"], 45);
    assert_eq!(
        group_rows(&data),
        vec![
            "checkout-canary 101/3 | 0",
            "checkout 35/3 | 35",
            // Only in the baseline: zeros on the comparison side.
            "cart 0/0 | 10",
            "other 0/0 of 0 | 0",
        ]
    );
    assert_eq!(data["groups"]["series"][2], json!(vec![0; 60]));
    // Two places: by max(total, baseline_total), `cart` (10) is dropped.
    let data = view_of(&h, body(2)).await;
    assert_eq!(
        group_rows(&data),
        vec![
            "checkout-canary 101/3 | 0",
            "checkout 35/3 | 35",
            "other 0/0 of 1 | 10",
        ]
    );
    // One place, and a baseline that outweighs the comparison side: the
    // listed group is the baseline's largest.
    let data = view_of(
        &h,
        json!({
            "group_by": SERVICE,
            "max_groups": 1,
            "conditions": condition("=", &["cart", "checkout"]),
            "diff": {"conditions": condition("=", &["checkout-canary", "cart"])},
        }),
    )
    .await;
    assert_eq!(
        group_rows(&data),
        vec!["checkout-canary 0/0 | 101", "other 45/5 of 2 | 10"]
    );
}

/// `focus` answers one function's callers and callees from every
/// selected sample, as two trees of the view's shape.
#[tokio::test]
async fn focus_answers_the_callers_and_callees_of_a_function() {
    let h = world_handler().await;
    let plain = view_of(&h, json!({})).await;
    let mut data = view_of(&h, json!({"focus": {"name": "main", "kind": "native"}})).await;
    let focus = data["focus"].clone();
    assert_eq!(
        (&focus["self"], &focus["total"], &focus["occurrences"]),
        (&json!(0), &json!(145), &json!(3))
    );
    assert!(focus.get("baseline_self").is_none() && focus.get("baseline_total").is_none());
    assert_eq!(
        tree_rows(&focus["callees"]),
        vec![
            "main:native 0/145",
            "main/work:native 122/122",
            "main/read:kernel 20/20",
            "main/gc:jvm 3/3",
        ]
    );
    // The outermost frame of every stack that holds it: no caller.
    assert_eq!(tree_rows(&focus["callers"]), vec!["main:native 145/145"]);
    // Each tree has its own string table.
    assert_eq!(focus["callers"]["names"], json!(["main", "native"]));
    // The rest of the answer is the plain view's.
    data.as_object_mut().unwrap().remove("focus");
    assert_eq!(data, plain);

    let data = view_of(&h, json!({"focus": {"name": "work", "kind": "native"}})).await;
    let focus = &data["focus"];
    assert_eq!(
        (&focus["self"], &focus["total"], &focus["occurrences"]),
        (&json!(122), &json!(122), &json!(1))
    );
    assert_eq!(tree_rows(&focus["callees"]), vec!["work:native 122/122"]);
    assert_eq!(
        tree_rows(&focus["callers"]),
        vec!["work:native 0/122", "work/main:native 122/122"]
    );

    // The kind is part of the identity; a function no sample holds is
    // zeros and two roots, not an error.
    for (name, kind) in [("work", ""), ("absent", "native"), ("all", ""), ("", "")] {
        let data = view_of(&h, json!({"focus": {"name": name, "kind": kind}})).await;
        let focus = &data["focus"];
        assert_eq!(
            (&focus["self"], &focus["total"], &focus["occurrences"]),
            (&json!(0), &json!(0), &json!(0))
        );
        let root = vec![format!("{name}:{kind} 0/0")];
        assert_eq!(tree_rows(&focus["callees"]), root);
        assert_eq!(tree_rows(&focus["callers"]), root);
    }

    // With `diff`: both sides in the sums and in the trees. The baseline
    // is `cart` alone.
    let data = view_of(
        &h,
        json!({
            "focus": {"name": "main", "kind": "native"},
            "conditions": condition("!=", &["cart"]),
            "diff": {"conditions": condition("=", &["cart"])},
            "group_by": SERVICE,
        }),
    )
    .await;
    let focus = &data["focus"];
    assert_eq!(
        (
            &focus["self"],
            &focus["total"],
            &focus["occurrences"],
            &focus["baseline_self"],
            &focus["baseline_total"]
        ),
        (&json!(0), &json!(135), &json!(2), &json!(0), &json!(10))
    );
    assert_eq!(
        tree_rows(&focus["callees"]),
        vec![
            "main:native 0/135 | 0/10",
            "main/work:native 115/115 | 7/7",
            "main/read:kernel 20/20 | 0/0",
            "main/gc:jvm 0/0 | 3/3",
        ]
    );
    assert_eq!(
        tree_rows(&focus["callers"]),
        vec!["main:native 135/135 | 10/10"]
    );
    // Asked together with `group_by`: both keys, each as on its own.
    assert_eq!(
        group_rows(&data),
        vec![
            "checkout-canary 101/3 | 0",
            "checkout 35/3 | 0",
            "cart 0/0 | 10",
            "other 0/0 of 0 | 0",
        ]
    );
}

/// The focus trees are built before the node budget and cut with it.
/// A Python-like service whose frames carry source files (and line
/// numbers, which are not stored), under the default tenant:
///
/// - sealed 1, `api`: cpu `[run@app/tasks.py, handle@app/views.py,
///   <module>@app/main.py]` 10 @1s; `[run@lib/pool.py, handle, <module>]`
///   6 @2s; `[read (kernel, no file), run@lib/pool.py, handle, <module>]`
///   4 @3s.
/// - live WAL 2, `api`: the first stack again, 5 @4s and 1 @5s.
///
/// Two functions are named `run`: one in `app/tasks.py`, one in
/// `lib/pool.py`. cpu: 5 rows, 26 in total.
async fn sources_handler() -> OtelProfilesHandler {
    let registries = make_registries();
    let python = |name| (name, "cpython");
    install_sealed(
        &registries,
        "default",
        1,
        vec![with_sources(
            profile_req(
                "api",
                CPU,
                &[
                    python("<module>"),
                    python("handle"),
                    python("run"),
                    python("run"),
                    ("read", "kernel"),
                ],
                &[&[2, 1, 0], &[3, 1, 0], &[4, 3, 1, 0]],
                &[(T0 + 1, 10, 0), (T0 + 2, 6, 1), (T0 + 3, 4, 2)],
            ),
            &[
                (0, "app/main.py", 3),
                (1, "app/views.py", 41),
                (2, "app/tasks.py", 17),
                (3, "lib/pool.py", 88),
            ],
        )],
    )
    .await;
    install_wal(
        &registries,
        "default",
        2,
        vec![with_sources(
            profile_req(
                "api",
                CPU,
                &[python("<module>"), python("handle"), python("run")],
                &[&[2, 1, 0]],
                // Another line of the same function: the same frame.
                &[(T0 + 4, 5, 0), (T0 + 5, 1, 0)],
            ),
            &[
                (0, "app/main.py", 3),
                (1, "app/views.py", 44),
                (2, "app/tasks.py", 19),
            ],
        )],
    )
    .await;
    make_handler_over(registries)
}

/// The whole `tree` and `top_functions` of a view over frames with
/// source files: the `file` column beside `name` and `kind`, all three
/// indexes into `tree.names`.
#[tokio::test]
async fn the_view_names_the_source_file_of_each_function() {
    let h = sources_handler().await;
    let data = view_of(&h, json!({})).await;
    assert_eq!((&data["total"], &data["rows"]), (&json!(26), &json!(5)));
    assert_eq!(
        data["tree"],
        json!({
            "names": [
                "all", "", "<module>", "cpython", "app/main.py", "handle", "app/views.py",
                "run", "app/tasks.py", "lib/pool.py", "read", "kernel"
            ],
            // all, <module>, handle, run (tasks.py), run (pool.py), read
            "name":   [0, 2, 5, 7, 7, 10],
            "kind":   [1, 3, 3, 3, 3, 11],
            // `all` and the kernel frame have no source file: the empty
            // string, `names[1]`.
            "file":   [1, 4, 6, 8, 9, 1],
            "parent": [-1, 0, 1, 2, 2, 4],
            "self":   [0, 0, 0, 16, 6, 4],
            "total":  [26, 26, 26, 16, 10, 4],
        })
    );
    // The two `run` are two functions.
    assert_eq!(
        data["top_functions"],
        json!({
            // run (tasks.py), run (pool.py), read, <module>, handle
            "name":  [7, 7, 10, 2, 5],
            "kind":  [3, 3, 11, 3, 3],
            "file":  [8, 9, 1, 4, 6],
            "self":  [16, 6, 4, 0, 0],
            "total": [16, 10, 4, 26, 26],
        })
    );
}

/// `focus` with a `file` is one function; without, every function of the
/// name and kind together.
#[tokio::test]
async fn focus_names_a_function_in_one_source_file_or_in_any() {
    let h = sources_handler().await;
    let run = |file: Option<&str>| {
        let mut focus = json!({"name": "run", "kind": "cpython"});
        if let Some(file) = file {
            focus["file"] = json!(file);
        }
        json!({"focus": focus})
    };

    let data = view_of(&h, run(Some("lib/pool.py"))).await;
    assert_eq!(
        data["focus"],
        json!({
            "self": 6,
            "total": 10,
            "occurrences": 2,
            // Who calls it: handle, called by <module>. Every node has a
            // source file, so the table holds no empty string.
            "callers": {
                "names": [
                    "run", "cpython", "lib/pool.py", "handle", "app/views.py", "<module>",
                    "app/main.py"
                ],
                "name":   [0, 3, 5],
                "kind":   [1, 1, 1],
                "file":   [2, 4, 6],
                "parent": [-1, 0, 1],
                "self":   [0, 0, 10],
                "total":  [10, 10, 10],
            },
            // What it calls: the kernel's read, which has no source file.
            "callees": {
                "names": ["run", "cpython", "lib/pool.py", "read", "kernel", ""],
                "name":   [0, 3],
                "kind":   [1, 4],
                "file":   [2, 5],
                "parent": [-1, 0],
                "self":   [6, 4],
                "total":  [10, 4],
            },
        })
    );

    let data = view_of(&h, run(Some("app/tasks.py"))).await;
    assert_eq!(
        (&data["focus"]["self"], &data["focus"]["total"]),
        (&json!(16), &json!(16))
    );

    // No file: both `run` as one function, whose own file is unknown.
    let data = view_of(&h, run(None)).await;
    let focus = &data["focus"];
    assert_eq!(
        (&focus["self"], &focus["total"], &focus["occurrences"]),
        (&json!(22), &json!(26), &json!(3))
    );
    assert_eq!(
        focus["callees"],
        json!({
            "names": ["run", "cpython", "read", "kernel"],
            "name":   [0, 2],
            "kind":   [1, 3],
            "parent": [-1, 0],
            "self":   [22, 4],
            "total":  [26, 4],
        })
    );
    assert_eq!(
        focus["callers"]["names"],
        json!([
            "run",
            "cpython",
            "handle",
            "app/views.py",
            "<module>",
            "app/main.py",
            ""
        ])
    );
    assert_eq!(focus["callers"]["file"], json!([6, 3, 5]));

    // A file the function is not in, and the function without a file:
    // nothing, and no error.
    for file in ["app/other.py", ""] {
        let data = view_of(&h, run(Some(file))).await;
        assert_eq!(
            (&data["focus"]["total"], &data["focus"]["occurrences"]),
            (&json!(0), &json!(0)),
            "{file:?}"
        );
    }
}

/// Samples without source files answer without a `file` column anywhere.
#[tokio::test]
async fn a_view_without_source_files_has_no_file_column() {
    let h = world_handler().await;
    let data = view_of(&h, json!({"focus": {"name": "main", "kind": "native"}})).await;
    for object in [
        &data["tree"],
        &data["top_functions"],
        &data["focus"]["callers"],
        &data["focus"]["callees"],
    ] {
        assert!(object.get("name").is_some() && object.get("file").is_none());
    }
}

#[tokio::test]
async fn the_focus_trees_are_cut_to_max_nodes_on_their_own() {
    let registries = make_registries();
    // `hub` is called by 150 functions and calls 150 others.
    let mut frames: Vec<(String, &str)> = vec![("hub".to_string(), "native")];
    for i in 0..150 {
        frames.push((format!("caller{i:03}"), "native"));
        frames.push((format!("callee{i:03}"), "native"));
    }
    let frames: Vec<(&str, &str)> = frames.iter().map(|(n, k)| (n.as_str(), *k)).collect();
    // Stack i, leaf first: callee i, hub, caller i.
    let stacks: Vec<Vec<i32>> = (0..150).map(|i| vec![2 * i + 2, 0, 2 * i + 1]).collect();
    let stacks: Vec<&[i32]> = stacks.iter().map(Vec::as_slice).collect();
    let samples: Vec<(u32, i64, i32)> = (0..150).map(|i| (T0 + 1, i as i64 + 1, i)).collect();
    install_sealed(
        &registries,
        "default",
        1,
        vec![profile_req("svc", CPU, &frames, &stacks, &samples)],
    )
    .await;
    let h = make_handler_over(registries);
    let data = view_of(
        &h,
        json!({"focus": {"name": "hub", "kind": "native"}, "max_nodes": 100}),
    )
    .await;
    let total: i64 = (1..=150).sum();
    let focus = &data["focus"];
    assert_eq!(
        (&focus["self"], &focus["total"], &focus["occurrences"]),
        (&json!(0), &json!(total), &json!(150))
    );
    for side in ["callers", "callees"] {
        let rows = tree_rows(&focus[side]);
        assert_eq!(rows.len(), 100, "{side}");
        assert_eq!(rows[0], format!("hub:native 0/{total}"));
        // 98 of the 150 children kept, the lightest 52 folded: 1..=52.
        let folded: i64 = (1..=52).sum();
        assert!(
            rows.contains(&format!("hub/other: {folded}/{folded}")),
            "{side}: {rows:?}"
        );
        let children: i64 = focus[side]["total"].as_array().unwrap()[1..]
            .iter()
            .map(|n| n.as_i64().unwrap())
            .sum();
        assert_eq!(children, total, "{side}: the root's total stays exact");
    }
}

/// A window that is not on bucket boundaries is snapped outward, and the
/// answer says which window it covers.
#[tokio::test]
async fn the_window_snaps_outward_to_the_timeline_buckets() {
    let h = world_handler().await;
    let v = call_on(&h, json!({"after": T0 + 2, "before": T0 + 62}))
        .await
        .unwrap();
    let data = &v["data"];
    // 60 s: one-second buckets, nothing to snap. The row at 1 s is
    // before the window, the one at 120 s after it.
    assert_eq!(data["window"], json!({"after": T0 + 2, "before": T0 + 62}));
    assert_eq!(data["total"], 20 + 7 + 3 + 60 + 40 + 5);

    let v = call_on(&h, json!({"after": T0 + 2, "before": T0 + 602}))
        .await
        .unwrap();
    let data = &v["data"];
    // 600 s: ten-second buckets; [T0 + 2, T0 + 602) snaps to
    // [T0, T0 + 610), which takes the row at 1 s in.
    assert_eq!(data["window"], json!({"after": T0, "before": T0 + 610}));
    assert_eq!(data["timeline"]["bucket_width_s"], 10);
    assert_eq!(data["timeline"]["values"].as_array().unwrap().len(), 61);
    assert_eq!(data["total"], 146);
}

#[tokio::test]
async fn profile_type_selects_the_type_read() {
    let h = world_handler().await;
    let data = view_of(&h, json!({"profile_type": "alloc_space"})).await;
    assert_eq!(data["profile_type"], "alloc_space");
    assert_eq!(data["unit"], "bytes");
    assert_eq!((&data["total"], &data["rows"]), (&json!(1000), &json!(1)));
    assert_eq!(
        tree_rows(&data["tree"]),
        vec![
            "all: 0/1000",
            "all/main:native 0/1000",
            "all/main/work:native 1000/1000"
        ]
    );
    // The list of types is the window's, whichever is read.
    assert_eq!(data["profile_types"].as_array().unwrap().len(), 2);

    // A type the window does not hold: an empty answer under its name.
    let data = view_of(&h, json!({"profile_type": "wall"})).await;
    assert_eq!(data["profile_type"], "wall");
    assert_eq!(data["unit"], "");
    assert_eq!((&data["total"], &data["rows"]), (&json!(0), &json!(0)));
    assert_eq!(tree_rows(&data["tree"]), vec!["all: 0/0"]);
    assert_eq!(data["status"], json!({"complete": true}));

    // The default follows the conditions: only alloc_space rows are left.
    let data = view_of(
        &h,
        json!({"conditions": [{"key": "profile.unit", "op": "=", "values": ["bytes"]}]}),
    )
    .await;
    assert_eq!(data["profile_type"], "alloc_space");
    assert_eq!(data["total"], 1000);
}

#[tokio::test]
async fn conditions_select_the_rows() {
    let h = world_handler().await;
    for (conditions, rows, total) in [
        (condition("=", &["cart"]), 2, 10),
        (condition("=", &["cart", "checkout"]), 5, 45),
        (condition("!=", &["checkout"]), 5, 111),
        (condition("=~", &["CHECK"]), 6, 136),
        (condition("=~", &["art", "canary"]), 5, 111),
        (condition("!~", &["check"]), 2, 10),
        (
            json!([
                {"key": SERVICE, "op": "=~", "values": ["check"]},
                {"key": SERVICE, "op": "!=", "values": ["checkout"]},
            ]),
            3,
            101,
        ),
    ] {
        let data = view_of(&h, json!({"conditions": conditions, "profile_type": "cpu"})).await;
        assert_eq!(
            (&data["rows"], &data["total"]),
            (&json!(rows), &json!(total)),
            "{conditions}"
        );
        assert_eq!(data["tree"]["total"][0], total, "{conditions}");
    }
    // The types are the selection's.
    let data = view_of(&h, json!({"conditions": condition("=", &["cart"])})).await;
    assert_eq!(
        data["profile_types"],
        json!([{"name": "cpu", "unit": "nanoseconds", "rows": 2, "total": 10}])
    );
    assert_eq!(
        tree_rows(&data["tree"]),
        vec![
            "all: 0/10",
            "all/main:native 0/10",
            "all/main/work:native 7/7",
            "all/main/gc:jvm 3/3"
        ]
    );
}

#[tokio::test]
async fn diff_compares_two_selections_node_by_node() {
    let h = world_handler().await;
    // Two condition sets over one window: no baseline window is given.
    let data = view_of(
        &h,
        json!({"diff": {"conditions": condition("=", &["checkout"])}}),
    )
    .await;
    assert_eq!(data["total"], 146);
    assert_eq!(
        tree_rows(&data["tree"]),
        vec![
            "all: 0/146 | 0/35",
            "all/main:native 0/145 | 0/35",
            "all/main/work:native 122/122 | 15/15",
            "all/main/read:kernel 20/20 | 20/20",
            "all/main/gc:jvm 3/3 | 0/0",
            "all/idle:kernel 1/1 | 0/0",
        ]
    );
    let baseline = &data["baseline"];
    assert_eq!(baseline["window"], data["window"]);
    assert_eq!(
        (&baseline["total"], &baseline["rows"]),
        (&json!(35), &json!(3))
    );
    let mut timeline = vec![0; 60];
    timeline[0] = 30;
    timeline[4] = 5;
    assert_eq!(
        baseline["timeline"],
        json!({"bucket_start_s": T0, "bucket_width_s": 15, "values": timeline})
    );

    // Two windows under the comparison's conditions: the baseline is the
    // first minute, its conditions default to the top-level ones.
    let data = view_of(
        &h,
        json!({
            "conditions": condition("=~", &["check"]),
            "diff": {"after": T0, "before": T0 + 60},
        }),
    )
    .await;
    assert_eq!(data["total"], 136);
    let baseline = &data["baseline"];
    assert_eq!(baseline["window"], json!({"after": T0, "before": T0 + 60}));
    assert_eq!(
        (&baseline["total"], &baseline["rows"]),
        (&json!(130), &json!(4))
    );
    assert_eq!(baseline["timeline"]["bucket_width_s"], 1);
    assert_eq!(baseline["timeline"]["values"].as_array().unwrap().len(), 60);
    assert_eq!(
        tree_rows(&data["tree"]),
        vec![
            "all: 0/136 | 0/130",
            "all/main:native 0/135 | 0/130",
            "all/main/work:native 115/115 | 110/110",
            "all/main/read:kernel 20/20 | 20/20",
            "all/idle:kernel 1/1 | 0/0",
        ]
    );

    // The baseline reads the comparison's profile type, even where the
    // baseline's own rows are mostly of another: an explicit empty
    // condition list is "every row".
    let data = view_of(
        &h,
        json!({
            "conditions": condition("=", &["cart"]),
            "diff": {"conditions": []},
        }),
    )
    .await;
    assert_eq!(data["profile_type"], "cpu");
    assert_eq!(
        (&data["total"], &data["baseline"]["total"]),
        (&json!(10), &json!(146))
    );

    // Without `diff`, nothing of a baseline is on the wire.
    let data = view_of(&h, json!({})).await;
    assert!(data.get("baseline").is_none());
    assert!(data["tree"].get("baseline_self").is_none());
    assert!(data["tree"].get("baseline_total").is_none());
    assert!(data["top_functions"].get("baseline_self").is_none());
    assert!(data["top_functions"].get("baseline_total").is_none());
}

#[tokio::test]
async fn top_functions_come_from_every_sample_and_follow_the_diff() {
    let h = world_handler().await;
    let data = view_of(&h, json!({})).await;
    assert_eq!(
        function_rows(&data),
        vec![
            "work:native 122/122",
            "read:kernel 20/20",
            "gc:jvm 3/3",
            "idle:kernel 1/1",
            "main:native 0/145",
        ]
    );
    // The cut is the request's; zero lists none.
    let data = view_of(&h, json!({"max_functions": 2})).await;
    assert_eq!(
        function_rows(&data),
        vec!["work:native 122/122", "read:kernel 20/20"]
    );
    let data = view_of(&h, json!({"max_functions": 0})).await;
    assert_eq!(function_rows(&data), Vec::<String>::new());

    // With a baseline, both sides per function; the cut keeps the
    // largest of either side's self, and the order is the comparison's.
    let diff = json!({"conditions": condition("=", &["checkout"])});
    let data = view_of(
        &h,
        json!({"conditions": condition("=", &["cart"]), "diff": diff}),
    )
    .await;
    assert_eq!(
        function_rows(&data),
        vec![
            "work:native 7/7 | 15/15",
            "gc:jvm 3/3 | 0/0",
            "main:native 0/10 | 0/35",
            "read:kernel 0/0 | 20/20",
        ]
    );
    let data = view_of(
        &h,
        json!({
            "conditions": condition("=", &["cart"]),
            "diff": diff,
            "max_functions": 2,
        }),
    )
    .await;
    assert_eq!(
        function_rows(&data),
        vec!["work:native 7/7 | 15/15", "read:kernel 0/0 | 20/20"]
    );
}

/// The samples of a span: `trace_id` and `span_id` conditions over a
/// sealed file and the live WAL.
#[tokio::test]
async fn trace_and_span_conditions_select_the_linked_samples() {
    let registries = make_registries();
    let frames = [("work", "native"), ("main", "native"), ("read", "kernel")];
    // Sealed: 10 and 20 link to trace 0x11 (spans 0xa1, 0xa2), 30 to
    // trace 0x22 (span 0xa3); 40 links to nothing.
    install_sealed(
        &registries,
        "default",
        1,
        vec![linked(
            profile_req(
                "checkout",
                CPU,
                &frames,
                &[&[0, 1], &[2, 1]],
                &[
                    (T0 + 1, 10, 0),
                    (T0 + 2, 20, 1),
                    (T0 + 3, 30, 0),
                    (T0 + 4, 40, 0),
                ],
            ),
            &[(0, 0x11, 0xa1), (1, 0x11, 0xa2), (2, 0x22, 0xa3)],
        )],
    )
    .await;
    // Live: one more sample of span 0xa2 in the chunk, and an unlinked
    // tail.
    install_wal(
        &registries,
        "default",
        2,
        vec![
            linked(
                profile_req(
                    "checkout",
                    CPU,
                    &frames,
                    &[&[0, 1]],
                    &[(T0 + 5, 1, 0), (T0 + 6, 2, 0)],
                ),
                &[(1, 0x11, 0xa2)],
            ),
            profile_req("checkout", CPU, &frames, &[&[0, 1]], &[(T0 + 7, 4, 0)]),
        ],
    )
    .await;
    let h = make_handler_over(registries);
    let trace = |byte: &str| byte.repeat(16);
    let span = |byte: &str| byte.repeat(8);
    let on = |key: &str, values: &[String]| json!({"key": key, "op": "=", "values": values});

    let data = view_of(&h, json!({})).await;
    assert_eq!((&data["rows"], &data["total"]), (&json!(7), &json!(107)));

    // A trace: the samples of its spans, wherever they are stored.
    let data = view_of(&h, json!({"conditions": [on("trace_id", &[trace("11")])]})).await;
    assert_eq!(data["status"], json!({"complete": true}));
    assert_eq!((&data["rows"], &data["total"]), (&json!(3), &json!(32)));
    assert_eq!(
        data["profile_types"],
        json!([{"name": "cpu", "unit": "nanoseconds", "rows": 3, "total": 32}])
    );
    assert_eq!(
        tree_rows(&data["tree"]),
        vec![
            "all: 0/32",
            "all/main:native 0/32",
            "all/main/read:kernel 20/20",
            "all/main/work:native 12/12",
        ]
    );

    // A span: only its samples. Hex in either case.
    let data = view_of(&h, json!({"conditions": [on("span_id", &[span("A2")])]})).await;
    assert_eq!((&data["rows"], &data["total"]), (&json!(2), &json!(22)));
    assert_eq!(
        function_rows(&data),
        vec!["read:kernel 20/20", "work:native 2/2", "main:native 0/22"]
    );
    // Several values OR; the id conditions AND with each other and with
    // the field conditions.
    let data = view_of(
        &h,
        json!({"conditions": [on("span_id", &[span("a1"), span("a3")])]}),
    )
    .await;
    assert_eq!((&data["rows"], &data["total"]), (&json!(2), &json!(40)));
    let data = view_of(
        &h,
        json!({"conditions": [
            on("trace_id", &[trace("11")]),
            on("span_id", &[span("a3")]),
        ]}),
    )
    .await;
    assert_eq!(
        (&data["rows"], &data["profile_type"]),
        (&json!(0), &Value::Null)
    );
    let data = view_of(
        &h,
        json!({"conditions": [
            on("trace_id", &[trace("11")]),
            {"key": SERVICE, "op": "!=", "values": ["checkout"]},
        ]}),
    )
    .await;
    assert_eq!(data["rows"], 0);
    // An id nothing links to; the all-zero id is "no link", not the
    // unlinked samples.
    for id in ["99", "00"] {
        let data = view_of(&h, json!({"conditions": [on("trace_id", &[trace(id)])]})).await;
        assert_eq!(data["rows"], 0, "trace {id}");
        assert_eq!(data["status"], json!({"complete": true}));
    }

    // The baseline of a comparison takes them too: a span against its
    // whole trace.
    let data = view_of(
        &h,
        json!({
            "conditions": [on("span_id", &[span("a2")])],
            "diff": {"conditions": [on("trace_id", &[trace("11")])]},
        }),
    )
    .await;
    assert_eq!(
        (&data["total"], &data["baseline"]["total"]),
        (&json!(22), &json!(32))
    );

    // Suggestions of the linked samples.
    let v = call_on(
        &h,
        json!({
            "after": T0,
            "before": T0 + 900,
            "conditions": [on("trace_id", &[trace("22")])],
            "suggest": {"key": "profile.type"},
        }),
    )
    .await
    .unwrap();
    assert_eq!(v["values"], json!([{"value": "cpu", "rows": 1}]));
}

#[tokio::test]
async fn suggest_lists_keys_and_values() {
    let h = world_handler().await;
    let window = json!({"after": T0, "before": T0 + 900});
    let ask = |suggest: Value| {
        let mut body = window.clone();
        body["suggest"] = suggest;
        call_on(&h, body)
    };

    let v = ask(json!({})).await.unwrap();
    assert_eq!(
        (&v["mode"], &v["status"], &v["type"]),
        (&json!("suggest"), &json!(200), &json!("profiles"))
    );
    assert_eq!(v["query_status"], json!({"complete": true}));
    assert_eq!(v["truncated"], false);
    assert!(v.get("values").is_none());
    let keys: Vec<&str> = v["keys"]
        .as_array()
        .unwrap()
        .iter()
        .map(|k| k.as_str().unwrap())
        .collect();
    for expected in [SERVICE, "profile.type", "profile.unit"] {
        assert!(keys.contains(&expected), "{expected} in {keys:?}");
    }
    assert!(keys.iter().all(|k| !k.starts_with('_')));

    let v = ask(json!({"term": "profile."})).await.unwrap();
    assert_eq!(v["keys"], json!(["profile.type", "profile.unit"]));
    let v = ask(json!({"term": "profile.", "max_items": 1}))
        .await
        .unwrap();
    assert_eq!(v["keys"], json!(["profile.type"]));
    assert_eq!(v["truncated"], true);

    // Values, most rows first; from the sealed files, the chunk and the
    // tail alike.
    let v = ask(json!({"key": SERVICE})).await.unwrap();
    assert!(v.get("keys").is_none());
    assert_eq!(
        v["values"],
        json!([
            {"value": "checkout", "rows": 4},
            {"value": "checkout-canary", "rows": 3},
            {"value": "cart", "rows": 2},
        ])
    );
    let v = ask(json!({"key": SERVICE, "term": "CAN"})).await.unwrap();
    assert_eq!(
        v["values"],
        json!([{"value": "checkout-canary", "rows": 3}])
    );
    let v = ask(json!({"key": "attributes.nope"})).await.unwrap();
    assert_eq!(v["values"], json!([]));

    // Outside the data's window: nothing.
    let v = call_on(
        &h,
        json!({"suggest": {}, "after": T0 + 5000, "before": T0 + 5900}),
    )
    .await
    .unwrap();
    assert_eq!(v["keys"], json!([]));
}

/// Suggestions come from the rows the request selects: its window, its
/// conditions and its profile type.
#[tokio::test]
async fn suggest_honours_the_conditions_and_the_profile_type() {
    let h = world_handler().await;
    let ask = |extra: Value, suggest: Value| {
        let mut body = json!({"after": T0, "before": T0 + 900, "suggest": suggest});
        body.as_object_mut()
            .unwrap()
            .extend(extra.as_object().unwrap().clone());
        call_on(&h, body)
    };

    // The profile type narrows the rows counted.
    let v = ask(
        json!({"profile_type": "alloc_space"}),
        json!({"key": SERVICE}),
    )
    .await
    .unwrap();
    assert_eq!(v["values"], json!([{"value": "checkout", "rows": 1}]));
    assert_eq!(v["query_status"], json!({"complete": true}));
    let v = ask(json!({"profile_type": "cpu"}), json!({"key": SERVICE}))
        .await
        .unwrap();
    assert_eq!(
        v["values"],
        json!([
            {"value": "checkout", "rows": 3},
            {"value": "checkout-canary", "rows": 3},
            {"value": "cart", "rows": 2},
        ])
    );
    // So do the conditions on other keys, and the window.
    let v = ask(
        json!({"conditions": condition("=", &["checkout"])}),
        json!({"key": "profile.type"}),
    )
    .await
    .unwrap();
    assert_eq!(
        v["values"],
        json!([{"value": "cpu", "rows": 3}, {"value": "alloc_space", "rows": 1}])
    );
    let v = call_on(
        &h,
        json!({
            "after": T0 + 60,
            "before": T0 + 900,
            "conditions": condition("=~", &["check"]),
            "suggest": {"key": SERVICE},
        }),
    )
    .await
    .unwrap();
    assert_eq!(
        v["values"],
        json!([
            {"value": "checkout", "rows": 1},
            {"value": "checkout-canary", "rows": 1},
        ])
    );
    // The conditions on the suggested key itself are left out, so the
    // values not picked stay listed; `profile_type` likewise for its
    // field.
    let v = ask(
        json!({"conditions": condition("=", &["cart"]), "profile_type": "cpu"}),
        json!({"key": SERVICE}),
    )
    .await
    .unwrap();
    assert_eq!(v["values"].as_array().unwrap().len(), 3);
    let v = ask(
        json!({"profile_type": "alloc_space"}),
        json!({"key": "profile.type"}),
    )
    .await
    .unwrap();
    assert_eq!(
        v["values"],
        json!([{"value": "cpu", "rows": 8}, {"value": "alloc_space", "rows": 1}])
    );
    // Keys: of the files holding a selected row; none when nothing is
    // selected.
    let v = ask(json!({"conditions": condition("=", &["cart"])}), json!({}))
        .await
        .unwrap();
    assert!(v["keys"].as_array().unwrap().contains(&json!(SERVICE)));
    let v = ask(
        json!({"conditions": condition("=", &["nobody"])}),
        json!({}),
    )
    .await
    .unwrap();
    assert_eq!(v["keys"], json!([]));
    let v = ask(json!({"profile_type": "wall"}), json!({"key": SERVICE}))
        .await
        .unwrap();
    assert_eq!(v["values"], json!([]));
}

#[tokio::test]
async fn max_nodes_folds_the_rest_into_other_with_exact_totals() {
    let registries = make_registries();
    // 150 stacks `[f<i>, main]` of value i + 1: 152 nodes with the root.
    let names: Vec<String> = (0..150).map(|i| format!("f{i:03}")).collect();
    let mut frames = vec![("main", "native")];
    frames.extend(names.iter().map(|n| (n.as_str(), "native")));
    let stacks: Vec<Vec<i32>> = (1..=150).map(|i| vec![i, 0]).collect();
    let stacks: Vec<&[i32]> = stacks.iter().map(Vec::as_slice).collect();
    let samples: Vec<(u32, i64, i32)> = (0..150).map(|i| (T0 + 1, i64::from(i) + 1, i)).collect();
    install_sealed(
        &registries,
        "default",
        1,
        vec![profile_req("svc", CPU, &frames, &stacks, &samples)],
    )
    .await;
    let h = make_handler_over(registries);
    let total: i64 = (1..=150).sum();

    let whole = view_of(&h, json!({})).await;
    assert_eq!(whole["tree"]["name"].as_array().unwrap().len(), 152);
    assert_eq!(whole["total"], total);

    // Below the minimum, the budget is the minimum.
    for max_nodes in [1, 100] {
        let data = view_of(&h, json!({"max_nodes": max_nodes})).await;
        let rows = tree_rows(&data["tree"]);
        assert_eq!(rows.len(), 100);
        assert_eq!(rows[0], format!("all: 0/{total}"));
        assert_eq!(rows[1], format!("all/main:native 0/{total}"));
        // The 97 heaviest stacks stay; the 53 lightest (1..=53) fold
        // into one node, which outweighs each of them.
        let folded: i64 = (1..=53).sum();
        assert_eq!(rows[2], format!("all/main/other: {folded}/{folded}"));
        assert_eq!(rows[3], "all/main/f149:native 150/150");
        assert!(rows.contains(&"all/main/f053:native 54/54".to_string()));
        assert!(!rows.iter().any(|r| r.starts_with("all/main/f052:")));
        assert_eq!(data["total"], total);
        // The top functions are those of the whole tree: the node
        // budget folds nodes, never functions.
        assert_eq!(function_rows(&data), function_rows(&whole));
    }
    let functions = function_rows(&whole);
    assert_eq!(functions.len(), MAX_FUNCTIONS_DEFAULT);
    assert_eq!(functions[0], "f149:native 150/150");

    // A function the cut tree does not name is still named: its name
    // joins the tree's string table. The lightest is folded away.
    let data = view_of(&h, json!({"max_nodes": 100, "max_functions": 1000})).await;
    let functions = function_rows(&data);
    assert_eq!(functions.len(), 151);
    assert_eq!(functions[149], "f000:native 1/1");
    assert_eq!(functions[150], format!("main:native 0/{total}"));
    assert!(!tree_rows(&data["tree"]).iter().any(|r| r.contains("f000")));
}

#[tokio::test]
async fn an_empty_window_is_an_empty_tree() {
    let h = world_handler().await;
    let v = call_on(&h, json!({"after": T0 + 6000, "before": T0 + 6900}))
        .await
        .unwrap();
    assert_eq!(
        v["data"],
        json!({
            "profile_type": null,
            "unit": "",
            "profile_types": [],
            "window": {"after": T0 + 6000, "before": T0 + 6900},
            "total": 0,
            "rows": 0,
            "tree": {
                "names": ["all", ""],
                "name": [0],
                "kind": [1],
                "parent": [-1],
                "self": [0],
                "total": [0],
            },
            "top_functions": {"name": [], "kind": [], "self": [], "total": []},
            "timeline": {
                "bucket_start_s": T0 + 6000,
                "bucket_width_s": 15,
                "values": vec![0; 60],
            },
            "status": {"complete": true},
        })
    );
    // An empty agent answers the default (last 15 minutes) view too.
    let v = call_on(&make_handler_over(make_registries()), json!({}))
        .await
        .unwrap();
    assert_eq!(v["data"]["profile_type"], Value::Null);
    assert_eq!(v["data"]["status"], json!({"complete": true}));
    let window = &v["data"]["window"];
    let span = window["before"].as_u64().unwrap() - window["after"].as_u64().unwrap();
    assert!((900..=930).contains(&span), "the default window: {window}");
}

#[tokio::test]
async fn a_tenant_reads_only_its_own_data() {
    let registries = make_registries();
    install_world(&registries, "acme").await;
    let h = make_handler_over(registries);
    let body = |tenant: Option<&str>| {
        let mut body = json!({"after": T0, "before": T0 + 900});
        if let Some(tenant) = tenant {
            body["tenant"] = json!(tenant);
        }
        body
    };
    let v = call_on(&h, body(Some("acme"))).await.unwrap();
    assert_eq!(v["data"]["total"], 146);
    // The default tenant holds nothing.
    let v = call_on(&h, body(None)).await.unwrap();
    assert_eq!(v["data"]["total"], 0);
    assert_eq!(v["data"]["profile_types"], json!([]));
}

/// A sealed file the registry tracks but that cannot be read is a failed
/// source: the answer is partial and the rest still counts.
#[tokio::test]
async fn an_unreadable_file_makes_the_answer_partial() {
    let registries = make_registries();
    install_world(&registries, "default").await;
    // Registry state only: no bytes behind it.
    crate::ledger::rpc::traces::fixtures::install_sfst(&registries, "default", 9, T0, T0 + 10)
        .await;
    let h = make_handler_over(registries);
    let data = view_of(&h, json!({})).await;
    assert_eq!(data["status"], json!({"partial": ["source_failure"]}));
    assert_eq!(data["total"], 146);
    let v = call_on(&h, json!({"suggest": {}, "after": T0, "before": T0 + 900}))
        .await
        .unwrap();
    assert_eq!(v["query_status"], json!({"partial": ["source_failure"]}));
}

#[tokio::test]
async fn a_request_over_the_admission_limit_answers_busy() {
    let registries = make_registries();
    install_world(&registries, "default").await;
    let h = make_handler_over(registries).with_concurrency(0);
    let data = view_of(&h, json!({"diff": {}})).await;
    assert_eq!(data["status"], json!({"partial": ["busy"]}));
    assert_eq!(data["total"], 0);
    assert_eq!(tree_rows(&data["tree"]), vec!["all: 0/0 | 0/0"]);
    assert_eq!(data["baseline"]["total"], 0);
    // A busy answer still has the shape asked for.
    let data = view_of(
        &h,
        json!({"group_by": SERVICE, "focus": {"name": "main", "kind": "native"}}),
    )
    .await;
    assert_eq!(data["status"], json!({"partial": ["busy"]}));
    assert_eq!(group_rows(&data), vec!["other 0/0 of 0"]);
    assert_eq!(data["focus"]["total"], 0);
    assert_eq!(
        tree_rows(&data["focus"]["callers"]),
        vec!["main:native 0/0"]
    );
    let v = call_on(&h, json!({"suggest": {"key": SERVICE}}))
        .await
        .unwrap();
    assert_eq!(v["values"], json!([]));
    assert_eq!(v["query_status"], json!({"partial": ["busy"]}));
    let v = call_on(&h, json!({"info": {}})).await.unwrap();
    assert_eq!(v["mode"], "info");
    assert_eq!(v["profile_types"], json!([]));
    assert_eq!(v["query_status"], json!({"partial": ["busy"]}));
    // A bad request is a client error first, not `busy`.
    assert!(
        call_on(&h, json!({"after": 10, "before": 5}))
            .await
            .is_err()
    );
}

// ── Transport status boundary ───────────────────────────────────────
//
// Shape errors fail request DESERIALIZATION in the bridge; the handler's
// own validation rejects the rest. Both answer 400 with the published
// `error_response` body. These cross `HandlerAdapter::handle_raw` — the
// same path the live bridge runs.

/// `payload` verbatim through `HandlerAdapter::handle_raw` (None = no
/// payload): the (status, body) the live bridge would transport.
async fn raw_call(payload: Option<&[u8]>) -> (u32, String) {
    use otel_bridge::function::{FunctionContext, HandlerAdapter, RawFunctionHandler};
    let adapter = HandlerAdapter::new(make_handler_over(make_registries()));
    let (tx, _rx) = tokio::sync::mpsc::unbounded_channel();
    let ctx = Arc::new(FunctionContext {
        function_call: Box::new(netdata_plugin_protocol::FunctionCall {
            transaction: "tx-raw".into(),
            timeout: 10,
            name: "otel-profiles".into(),
            args: vec![],
            access: None,
            source: None,
            payload: payload.map(|b| b.to_vec()),
        }),
        cancellation_token: CancellationToken::new(),
        outbound_tx: tx,
    });
    let res = adapter.handle_raw(ctx).await;
    (
        res.status,
        String::from_utf8_lossy(&res.payload).into_owned(),
    )
}

/// The `errorMessage` of a 400 body, which must be exactly
/// `{"status": 400, "errorMessage": …}`.
fn bad_request_message(payload: &[u8], status: u32, body: &str) -> String {
    let shown = String::from_utf8_lossy(payload);
    assert_eq!(status, 400, "for {shown}: {body}");
    let v: Value = serde_json::from_str(body).expect("a JSON body");
    assert_eq!(v["status"], 400, "for {shown}: {body}");
    assert_eq!(v.as_object().unwrap().len(), 2, "for {shown}: {body}");
    v["errorMessage"].as_str().expect("a message").to_string()
}

#[tokio::test]
async fn a_call_without_a_payload_is_the_default_view() {
    let (status, body) = raw_call(None).await;
    assert_eq!(status, 200, "{body}");
    let v: Value = serde_json::from_str(&body).unwrap();
    assert_eq!(v["type"], "profiles");
    assert_eq!(v["data"]["profile_type"], Value::Null);
}

#[tokio::test]
async fn shape_errors_are_transport_400s() {
    for (payload, needle) in [
        (&br#"{"suggest": {"bogus": 1}}"#[..], "unknown field"),
        (
            br#"{"info": {}, "after": 1}"#,
            "cannot mix the info selector with 'after'",
        ),
        (
            br#"{"info": {}, "suggest": {}}"#,
            "conflicting mode selectors",
        ),
        (br#"{"info": true}"#, "invalid info selector"),
        (br#"{"diff": []}"#, "invalid diff: expected an object"),
        (br#"{"group_by": 5}"#, "invalid request"),
        (br#"{"max_groups": "many"}"#, "invalid request"),
        (br#"{"focus": "work"}"#, "invalid focus: expected an object"),
        (br#"{"focus": {"name": "work"}}"#, "missing field `kind`"),
        (
            br#"{"focus": {"name": "work", "kind": "", "x": 1}}"#,
            "unknown field",
        ),
        (
            br#"{"suggest": {}, "group_by": "k"}"#,
            "cannot mix the suggest selector with 'group_by'",
        ),
        (
            br#"{"info": {}, "focus": {"name": "f", "kind": ""}}"#,
            "cannot mix the info selector with 'focus'",
        ),
        (
            br#"{"conditions": [{"key": "k", "op": "~", "values": ["x"]}]}"#,
            "unknown variant",
        ),
        (br#"[]"#, "otel-profiles request object"),
    ] {
        let (status, body) = raw_call(Some(payload)).await;
        let message = bad_request_message(payload, status, &body);
        assert!(
            message.starts_with("Invalid request: ") && message.contains(needle),
            "for {}: {message}",
            String::from_utf8_lossy(payload)
        );
    }
}

#[tokio::test]
async fn requests_the_handler_rejects_are_400s_too() {
    let many_values = format!(
        r#"{{"conditions": [{{"key": "k", "op": "=", "values": [{}]}}]}}"#,
        vec![r#""v""#; CONDITION_VALUES_MAX + 1].join(",")
    );
    let many_conditions = format!(
        r#"{{"conditions": [{}]}}"#,
        vec![r#"{"key": "k", "op": "=", "values": ["v"]}"#; CONDITIONS_MAX + 1].join(",")
    );
    let long_value = format!(
        r#"{{"conditions": [{{"key": "k", "op": "=", "values": ["{}"]}}]}}"#,
        "v".repeat(REQUEST_TEXT_MAX_BYTES + 1)
    );
    let long = "v".repeat(REQUEST_TEXT_MAX_BYTES + 1);
    let long_group = format!(r#"{{"group_by": "{long}"}}"#);
    let long_focus_name = format!(r#"{{"focus": {{"name": "{long}", "kind": ""}}}}"#);
    let long_focus_kind = format!(r#"{{"focus": {{"name": "f", "kind": "{long}"}}}}"#);
    let long_focus_file = format!(r#"{{"focus": {{"name": "f", "kind": "", "file": "{long}"}}}}"#);
    for (payload, needle) in [
        (&br#"{"after": 200, "before": 100}"#[..], "invalid window"),
        (br#"{"before": 99999999999}"#, "'before' is outside"),
        (
            br#"{"conditions": [{"key": "", "op": "=", "values": ["x"]}]}"#,
            "a key is empty",
        ),
        (
            br#"{"conditions": [{"key": "k", "op": "!=", "values": []}]}"#,
            "has no values",
        ),
        (
            br#"{"conditions": [{"key": "k", "op": "=~", "values": [""]}]}"#,
            "empty substring term",
        ),
        (many_values.as_bytes(), "more than 64"),
        (many_conditions.as_bytes(), "exceed the limit of 32"),
        (long_value.as_bytes(), "'value' is 1025 bytes"),
        (br#"{"profile_type": ""}"#, "'profile_type' is empty"),
        (
            br#"{"conditions": [{"key": "trace_id", "op": "!=", "values": ["0af7651916cd43dd8448eb211c80319c"]}]}"#,
            "the condition on \"trace_id\" supports only the '=' operator",
        ),
        (
            br#"{"conditions": [{"key": "span_id", "op": "=~", "values": ["b7ad"]}]}"#,
            "the condition on \"span_id\" supports only the '=' operator",
        ),
        (
            br#"{"conditions": [{"key": "trace_id", "op": "=", "values": ["b7ad6b7169203331"]}]}"#,
            "trace id must be 32 hex characters",
        ),
        (
            br#"{"conditions": [{"key": "span_id", "op": "=", "values": ["b7ad6b716920333z"]}]}"#,
            "span id must be 16 hex characters",
        ),
        (
            br#"{"conditions": [{"key": "trace_id", "op": "=", "values": []}]}"#,
            "the condition on \"trace_id\" has no values",
        ),
        (
            br#"{"diff": {"conditions": [{"key": "span_id", "op": "!~", "values": ["x"]}]}}"#,
            "diff: the condition on \"span_id\" supports only the '=' operator",
        ),
        (
            br#"{"suggest": {}, "conditions": [{"key": "trace_id", "op": "=", "values": ["x"]}]}"#,
            "trace id must be 32 hex characters",
        ),
        (
            br#"{"suggest": {}, "profile_type": ""}"#,
            "'profile_type' is empty",
        ),
        (
            br#"{"suggest": {}, "conditions": [{"key": "", "op": "=", "values": ["x"]}]}"#,
            "a key is empty",
        ),
        (
            br#"{"diff": {"after": 200, "before": 100}}"#,
            "diff: invalid window",
        ),
        (
            br#"{"diff": {"conditions": [{"key": "", "op": "=", "values": ["x"]}]}}"#,
            "a key is empty",
        ),
        (br#"{"suggest": {"max_items": 0}}"#, "zero 'max_items'"),
        (
            br#"{"suggest": {"max_items": 201}}"#,
            "exceeds the maximum 200",
        ),
        (br#"{"suggest": {"key": ""}}"#, "'key' is empty"),
        (br#"{"group_by": ""}"#, "'group_by' is empty"),
        (
            br#"{"group_by": "trace_id"}"#,
            "'group_by' cannot be \"trace_id\": it is not a storage field",
        ),
        (
            br#"{"group_by": "span_id"}"#,
            "'group_by' cannot be \"span_id\": it is not a storage field",
        ),
        (long_group.as_bytes(), "'group_by' is 1025 bytes"),
        (long_focus_name.as_bytes(), "'focus.name' is 1025 bytes"),
        (long_focus_kind.as_bytes(), "'focus.kind' is 1025 bytes"),
        (long_focus_file.as_bytes(), "'focus.file' is 1025 bytes"),
        (
            br#"{"suggest": {}, "after": 200, "before": 100}"#,
            "invalid window",
        ),
    ] {
        let (status, body) = raw_call(Some(payload)).await;
        let message = bad_request_message(payload, status, &body);
        assert!(
            message.contains("invalid otel-profiles request: ") && message.contains(needle),
            "for {}: {message}",
            String::from_utf8_lossy(payload)
        );
    }
}

/// A capture failure is the caller's only when a narrower request fits;
/// a broken download cache is the agent's.
#[test]
fn capture_failures_split_between_the_caller_and_the_agent() {
    use netdata_plugin_error::NetdataPluginError;
    assert!(matches!(
        capture_error(CaptureError::TooLarge {
            at_least: 200,
            capacity: 100
        }),
        NetdataPluginError::BadRequest { .. }
    ));
    assert!(matches!(
        capture_error(CaptureError::EvictionFailed),
        NetdataPluginError::FunctionHandler { .. }
    ));
}

#[test]
fn the_declaration_is_a_paid_sensitive_global_function() {
    let d = make_handler_over(make_registries()).declaration();
    assert_eq!(d.name, "otel-profiles");
    assert!(d.global);
    assert_eq!(d.tags.as_deref(), Some("profiles"));
    assert_eq!(
        d.access,
        Some(
            HttpAccess::SIGNED_ID
                | HttpAccess::SAME_SPACE
                | HttpAccess::COMMERCIAL_SPACE
                | HttpAccess::SENSITIVE_DATA
        )
    );
}
