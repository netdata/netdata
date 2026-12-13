//! Tests for the `otel-profiles` wire types in `wire.rs` (this file is
//! its child `mod tests`): which JSON shape selects which
//! [`ProfilesMode`], every strictness rule that turns a bad request into
//! a transport 400 before the handler runs, and the exact JSON of the
//! responses' fixed parts.
//!
//! Not pinned here: semantic validation (windows, limits — the handler's)
//! and the data responses end to end (`handler/tests.rs`).
use super::*;
use serde_json::json;

fn req(v: serde_json::Value) -> OtelProfilesRequest {
    serde_json::from_value(v).expect("request deserializes")
}

fn req_err(v: serde_json::Value) -> String {
    serde_json::from_value::<OtelProfilesRequest>(v)
        .expect_err("request must be rejected")
        .to_string()
}

fn view(v: serde_json::Value) -> ViewParams {
    match req(v).mode {
        ProfilesMode::View(params) => params,
        other => panic!("expected the view, got {other:?}"),
    }
}

#[test]
fn no_selector_is_the_view_with_defaults() {
    let params = view(json!({}));
    assert_eq!((params.after, params.before), (0, 0));
    assert!(params.conditions.is_empty());
    assert_eq!(params.profile_type, None);
    assert_eq!(params.node_budget(), MAX_NODES_DEFAULT);
    assert_eq!(params.function_budget(), MAX_FUNCTIONS_DEFAULT);
    assert!(params.diff.is_none());
    assert_eq!(params.group_by, None);
    assert_eq!(params.group_budget(), MAX_GROUPS_DEFAULT);
    assert!(params.focus.is_none());
}

#[test]
fn the_view_reads_every_top_level_field() {
    let request = req(json!({
        "tenant": "acme",
        "after": -3600,
        "before": 1700000000,
        "conditions": [
            {"key": "resource.attributes.service.name", "op": "=", "values": ["a", "b"]},
            {"key": "attributes.thread.name", "op": "!=", "values": ["main"]},
            {"key": "profile.unit", "op": "=~", "values": ["sec"]},
            {"key": "scope.name", "op": "!~", "values": ["x"]},
        ],
        "profile_type": "cpu",
        "max_nodes": 500,
        "max_functions": 7,
        "diff": {"after": 1, "before": 2, "conditions": []},
        "group_by": "resource.attributes.service.name",
        "max_groups": 3,
        "focus": {"name": "work", "kind": ""},
    }));
    assert_eq!(request.tenant.as_deref(), Some("acme"));
    let ProfilesMode::View(params) = request.mode else {
        panic!("the view");
    };
    assert_eq!((params.after, params.before), (-3600, 1_700_000_000));
    assert_eq!(
        params.conditions.iter().map(|c| c.op).collect::<Vec<_>>(),
        vec![
            OpWire::Eq,
            OpWire::Ne,
            OpWire::Contains,
            OpWire::NotContains
        ]
    );
    assert_eq!(params.conditions[0].key, "resource.attributes.service.name");
    assert_eq!(params.conditions[0].values, vec!["a", "b"]);
    assert_eq!(params.profile_type.as_deref(), Some("cpu"));
    assert_eq!(params.node_budget(), 500);
    assert_eq!(params.function_budget(), 7);
    assert_eq!(
        params.group_by.as_deref(),
        Some("resource.attributes.service.name")
    );
    assert_eq!(params.group_budget(), 3);
    let focus = params.focus.expect("a focus");
    assert_eq!((&*focus.name, &*focus.kind), ("work", ""));
    let diff = params.diff.expect("a baseline");
    assert_eq!((diff.after, diff.before), (1, 2));
    // Present and empty is "no conditions", not "the top-level ones".
    assert_eq!(diff.conditions.map(|c| c.len()), Some(0));
    // Absent: the top-level conditions apply (the handler's default).
    assert!(view(json!({"diff": {}})).diff.unwrap().conditions.is_none());
}

#[test]
fn max_nodes_is_held_to_its_range() {
    let budget = |n: u64| view(json!({"max_nodes": n})).node_budget();
    assert_eq!(budget(0), MAX_NODES_MIN);
    assert_eq!(budget(99), MAX_NODES_MIN);
    assert_eq!(budget(100), 100);
    assert_eq!(budget(20_000), 20_000);
    assert_eq!(budget(20_001), MAX_NODES_MAX);
    assert_eq!(budget(u64::MAX), MAX_NODES_MAX);
    assert!(req_err(json!({"max_nodes": -1})).contains("invalid request"));
    assert!(req_err(json!({"max_nodes": "many"})).contains("invalid request"));
}

#[test]
fn max_functions_is_cut_to_its_maximum() {
    let budget = |n: u64| view(json!({"max_functions": n})).function_budget();
    // Zero is a valid ask: no function is listed.
    assert_eq!(budget(0), 0);
    assert_eq!(budget(1), 1);
    assert_eq!(budget(1_000), 1_000);
    assert_eq!(budget(1_001), MAX_FUNCTIONS_MAX);
    assert_eq!(budget(u64::MAX), MAX_FUNCTIONS_MAX);
    assert!(req_err(json!({"max_functions": -1})).contains("invalid request"));
    assert!(req_err(json!({"max_functions": "all"})).contains("invalid request"));
}

#[test]
fn max_groups_is_held_to_its_range() {
    let budget = |n: u64| view(json!({"group_by": "k", "max_groups": n})).group_budget();
    assert_eq!(budget(0), MAX_GROUPS_MIN);
    assert_eq!(budget(1), 1);
    assert_eq!(budget(50), 50);
    assert_eq!(budget(51), MAX_GROUPS_MAX);
    assert_eq!(budget(u64::MAX), MAX_GROUPS_MAX);
    // Read on its own too; it then has nothing to cut.
    assert_eq!(view(json!({"max_groups": 4})).group_budget(), 4);
    assert!(req_err(json!({"max_groups": -1})).contains("invalid request"));
    assert!(req_err(json!({"max_groups": "all"})).contains("invalid request"));
}

/// The grouping field is any string on the wire (the handler refuses the
/// empty one and the link keys); the focus is a strict object of two
/// strings.
#[test]
fn group_by_and_focus_shapes() {
    assert_eq!(view(json!({"group_by": ""})).group_by.as_deref(), Some(""));
    // `null` reads as absent, as it does for `profile_type`.
    assert_eq!(view(json!({"group_by": null})).group_by, None);
    assert_eq!(view(json!({"profile_type": null})).profile_type, None);
    let focus = view(json!({"focus": {"name": "", "kind": "native"}})).focus;
    let focus = focus.expect("a focus");
    assert_eq!((&*focus.name, &*focus.kind), ("", "native"));
    // No source file named: the function in any file.
    assert_eq!(focus.file, None);
    let file = |file: serde_json::Value| {
        view(json!({"focus": {"name": "run", "kind": "cpython", "file": file}}))
            .focus
            .expect("a focus")
            .file
    };
    assert_eq!(file(json!("app/tasks.py")).as_deref(), Some("app/tasks.py"));
    // The empty string is the function without a known file; `null` is
    // no file named.
    assert_eq!(file(json!("")).as_deref(), Some(""));
    assert_eq!(file(json!(null)), None);
    for (body, needle) in [
        (json!({"group_by": 7}), "invalid request"),
        (json!({"group_by": ["a"]}), "invalid request"),
        (
            json!({"focus": "work"}),
            "invalid focus: expected an object",
        ),
        (
            json!({"focus": ["work", ""]}),
            "invalid focus: expected an object",
        ),
        (json!({"focus": null}), "invalid focus: expected an object"),
        (json!({"focus": {}}), "missing field `name`"),
        (json!({"focus": {"name": "work"}}), "missing field `kind`"),
        (
            json!({"focus": {"name": "work", "kind": 1}}),
            "invalid request",
        ),
        (
            json!({"focus": {"name": "work", "kind": "", "depth": 2}}),
            "unknown field",
        ),
        (
            json!({"focus": {"name": "work", "kind": "", "file": 3}}),
            "invalid request",
        ),
    ] {
        let message = req_err(body.clone());
        assert!(message.contains(needle), "for {body}: {message}");
    }
}

/// The link keys are conditions like any other on the wire; the handler
/// reads their values as ids.
#[test]
fn the_link_keys_are_ordinary_conditions_on_the_wire() {
    let params = view(json!({"conditions": [
        {"key": "trace_id", "op": "=", "values": ["0af7651916cd43dd8448eb211c80319c"]},
        {"key": "span_id", "op": "=", "values": ["b7ad6b7169203331"]},
    ]}));
    assert_eq!(
        params
            .conditions
            .iter()
            .map(|c| &*c.key)
            .collect::<Vec<_>>(),
        vec![TRACE_ID_KEY, SPAN_ID_KEY]
    );
}

#[test]
fn the_selectors_pick_their_modes() {
    assert!(matches!(req(json!({"info": {}})).mode, ProfilesMode::Info));
    // `tenant` rides beside a selector.
    let request = req(json!({"info": {}, "tenant": "acme"}));
    assert_eq!(request.tenant.as_deref(), Some("acme"));

    let ProfilesMode::Suggest(params) = req(json!({"suggest": {}})).mode else {
        panic!("suggest");
    };
    assert_eq!(
        (
            params.after,
            params.before,
            &params.key,
            &params.term,
            params.max_items
        ),
        (0, 0, &None, &None, None)
    );
    assert!(params.conditions.is_empty() && params.profile_type.is_none());
    // Suggestions read the top-level selection: the window, the
    // conditions and the profile type.
    let ProfilesMode::Suggest(params) = req(json!({
        "suggest": {"key": "profile.type", "term": "cp", "max_items": 5},
        "after": -600,
        "before": 0,
        "conditions": [{"key": "scope.name", "op": "=", "values": ["x"]}],
        "profile_type": "cpu",
    }))
    .mode
    else {
        panic!("suggest");
    };
    assert_eq!((params.after, params.before), (-600, 0));
    assert_eq!(params.conditions.len(), 1);
    assert_eq!(params.conditions[0].key, "scope.name");
    assert_eq!(params.profile_type.as_deref(), Some("cpu"));
    assert_eq!(params.key.as_deref(), Some("profile.type"));
    assert_eq!(params.term.as_deref(), Some("cp"));
    assert_eq!(params.max_items, Some(5));
}

#[test]
fn an_unknown_top_level_key_is_ignored_in_every_mode() {
    assert!(matches!(
        req(json!({"timeout": 30, "info": {}})).mode,
        ProfilesMode::Info
    ));
    assert!(matches!(
        req(json!({"timeout": 30, "suggest": {}})).mode,
        ProfilesMode::Suggest(_)
    ));
    assert!(matches!(
        req(json!({"timeout": 30, "last": 200, "query": "x"})).mode,
        ProfilesMode::View(_)
    ));
}

#[test]
fn malformed_requests_are_rejected() {
    for (body, needle) in [
        (
            json!({"info": {}, "suggest": {}}),
            "conflicting mode selectors: info, suggest",
        ),
        // Reported as the conflict even when a selector is also malformed.
        (
            json!({"info": null, "suggest": 7}),
            "conflicting mode selectors",
        ),
        (json!({"info": {"x": 1}}), "invalid info selector"),
        (
            json!({"info": true}),
            "invalid info selector: expected an object",
        ),
        (json!({"info": null}), "invalid info selector"),
        (
            json!({"info": {}, "after": 1}),
            "cannot mix the info selector with 'after'",
        ),
        (
            json!({"info": {}, "conditions": []}),
            "cannot mix the info selector with 'conditions'",
        ),
        (
            json!({"suggest": []}),
            "invalid suggest selector: expected an object",
        ),
        (json!({"suggest": {"bogus": 1}}), "unknown field"),
        (
            json!({"suggest": {"max_items": -1}}),
            "invalid suggest selector",
        ),
        (
            json!({"info": {}, "max_functions": 5}),
            "cannot mix the info selector with 'max_functions'",
        ),
        (
            json!({"suggest": {}, "max_nodes": 100}),
            "cannot mix the suggest selector with 'max_nodes'",
        ),
        (
            json!({"suggest": {}, "max_functions": 5}),
            "cannot mix the suggest selector with 'max_functions'",
        ),
        (
            json!({"suggest": {}, "diff": {}}),
            "cannot mix the suggest selector with 'diff'",
        ),
        (
            json!({"suggest": {}, "group_by": "k"}),
            "cannot mix the suggest selector with 'group_by'",
        ),
        (
            json!({"suggest": {}, "max_groups": 5}),
            "cannot mix the suggest selector with 'max_groups'",
        ),
        (
            json!({"suggest": {}, "focus": {"name": "f", "kind": ""}}),
            "cannot mix the suggest selector with 'focus'",
        ),
        (
            json!({"info": {}, "group_by": "k"}),
            "cannot mix the info selector with 'group_by'",
        ),
        (
            json!({"info": {}, "max_groups": 5}),
            "cannot mix the info selector with 'max_groups'",
        ),
        (
            json!({"info": {}, "focus": {"name": "f", "kind": ""}}),
            "cannot mix the info selector with 'focus'",
        ),
        (
            json!({"suggest": {}, "profile_type": 7}),
            "invalid suggest request",
        ),
        (
            json!({"suggest": {}, "conditions": [{"key": "k", "op": ">", "values": ["v"]}]}),
            "unknown variant",
        ),
        (
            json!({"suggest": {}, "after": "soon"}),
            "invalid suggest request",
        ),
        (json!({"after": "soon"}), "invalid request"),
        (json!({"after": null}), "invalid request"),
        (json!({"profile_type": 7}), "invalid request"),
        (json!({"conditions": {}}), "invalid request"),
        (
            json!({"conditions": [{"key": "k", "op": "=", "values": ["v"], "x": 1}]}),
            "unknown field",
        ),
        (
            json!({"conditions": [{"key": "k", "op": ">", "values": ["v"]}]}),
            "unknown variant",
        ),
        (
            json!({"conditions": [{"key": "k", "op": "=", "values": [1]}]}),
            "invalid request",
        ),
        (
            json!({"conditions": [{"key": "k", "op": "="}]}),
            "missing field",
        ),
        (json!({"diff": []}), "invalid diff: expected an object"),
        (json!({"diff": null}), "invalid diff: expected an object"),
        (json!({"diff": {"window": 1}}), "unknown field"),
        (json!([]), "an otel-profiles request object"),
        (json!("info"), "an otel-profiles request object"),
    ] {
        let message = req_err(body.clone());
        assert!(message.contains(needle), "for {body}: {message}");
    }
    // A duplicate top-level key (not expressible as a `json!` literal).
    let duplicate = serde_json::from_slice::<OtelProfilesRequest>(
        br#"{"info": {}, "tenant": "a", "tenant": "b"}"#,
    )
    .expect_err("duplicate key");
    assert!(duplicate.to_string().contains("duplicate field"));
}

#[test]
fn info_response_shape() {
    use sfsq::profiles::{PartialReason, QueryStatus, StoredType, StoredTypes};
    let stored = StoredTypes {
        types: vec![StoredType {
            name: "cpu".into(),
            unit: "nanoseconds".into(),
            rows: 7,
        }],
        status: QueryStatus::Complete.with(PartialReason::RemoteUnavailable),
    };
    let v = serde_json::to_value(OtelProfilesResponse::Info(InfoResponse::new(stored))).unwrap();
    assert_eq!(
        v,
        json!({
            "mode": "info",
            "version": 1,
            "status": 200,
            "type": "profiles",
            "has_history": true,
            "v": 3,
            "accepted_params": [
                "info", "suggest", "diff", "tenant", "after", "before", "conditions",
                "profile_type", "max_nodes", "max_functions", "group_by", "max_groups", "focus"
            ],
            "required_params": [],
            "help": "Query and visualize OpenTelemetry profiles.",
            "profile_types": [{"name": "cpu", "unit": "nanoseconds", "rows": 7}],
            "query_status": {"partial": ["remote_unavailable"]},
        })
    );
}

/// Every accepted param is a key the request reads: the raw struct's
/// fields are the list (a renamed field would break one side only).
#[test]
fn accepted_params_are_exactly_the_keys_the_request_reads() {
    // A body with every accepted key set to a wrong-typed value: each
    // one is either refused by name or selects its mode, never ignored.
    for &param in ACCEPTED_PARAMS {
        if param == "tenant" {
            continue;
        }
        let mut body = serde_json::Map::new();
        body.insert(param.to_string(), json!(false));
        let message = req_err(serde_json::Value::Object(body));
        assert!(message.contains("invalid"), "{param}: {message}");
    }
    assert_eq!(req(json!({"tenant": "t"})).tenant.as_deref(), Some("t"));
}

#[test]
fn suggest_response_shapes() {
    use sfsq::profiles::{QueryStatus, SuggestData, SuggestedValue, Suggestions};
    let keys = SuggestResponse::new(SuggestData {
        items: Suggestions::Keys(vec!["profile.type".into()]),
        truncated: true,
        status: QueryStatus::Complete,
    });
    assert_eq!(
        serde_json::to_value(OtelProfilesResponse::Suggest(keys)).unwrap(),
        json!({
            "mode": "suggest",
            "status": 200,
            "type": "profiles",
            "keys": ["profile.type"],
            "truncated": true,
            "query_status": {"complete": true},
        })
    );
    let values = SuggestResponse::new(SuggestData {
        items: Suggestions::Values(vec![SuggestedValue {
            value: "cpu".into(),
            rows: 7,
        }]),
        truncated: false,
        status: QueryStatus::Complete.with(sfsq::profiles::PartialReason::RemoteUnavailable),
    });
    assert_eq!(
        serde_json::to_value(OtelProfilesResponse::Suggest(values)).unwrap(),
        json!({
            "mode": "suggest",
            "status": 200,
            "type": "profiles",
            "values": [{"value": "cpu", "rows": 7}],
            "truncated": false,
            "query_status": {"partial": ["remote_unavailable"]},
        })
    );
}

#[test]
fn the_tree_wire_renames_the_value_columns_and_omits_an_absent_baseline() {
    let tree = sfsq::profiles::Tree {
        names: vec!["all".into(), "".into()],
        name: vec![0],
        kind: vec![1],
        file: None,
        parent: vec![-1],
        self_value: vec![0],
        total_value: vec![i64::MAX],
        baseline_self: None,
        baseline_total: None,
    };
    let mut with_baseline = tree.clone();
    with_baseline.baseline_self = Some(vec![0]);
    with_baseline.baseline_total = Some(vec![-5]);
    assert_eq!(
        serde_json::to_value(TreeWire::from(tree)).unwrap(),
        json!({
            "names": ["all", ""],
            "name": [0],
            "kind": [1],
            "parent": [-1],
            "self": [0],
            // 64-bit values are JSON numbers.
            "total": [9223372036854775807i64],
        })
    );
    let v = serde_json::to_value(TreeWire::from(with_baseline)).unwrap();
    assert_eq!(v["baseline_self"], json!([0]));
    assert_eq!(v["baseline_total"], json!([-5]));
}

/// The `file` column is on the wire only when the engine has one.
#[test]
fn the_file_column_is_on_the_wire_only_when_a_file_is_known() {
    let tree = sfsq::profiles::Tree {
        names: vec!["all".into(), "".into(), "run".into(), "a.py".into()],
        name: vec![0, 2],
        kind: vec![1, 1],
        file: Some(vec![1, 3]),
        parent: vec![-1, 0],
        self_value: vec![0, 4],
        total_value: vec![4, 4],
        baseline_self: None,
        baseline_total: None,
    };
    let v = serde_json::to_value(TreeWire::from(tree)).unwrap();
    assert_eq!(v["file"], json!([1, 3]));
    let top = sfsq::profiles::TopFunctions {
        name: vec![2],
        kind: vec![1],
        file: Some(vec![3]),
        self_value: vec![4],
        total_value: vec![4],
        baseline_self: None,
        baseline_total: None,
    };
    let v = serde_json::to_value(TopFunctionsWire::from(top.clone())).unwrap();
    assert_eq!(
        v,
        json!({"name": [2], "kind": [1], "file": [3], "self": [4], "total": [4]})
    );
    let without = sfsq::profiles::TopFunctions { file: None, ..top };
    let v = serde_json::to_value(TopFunctionsWire::from(without)).unwrap();
    assert!(v.get("file").is_none());
}

#[test]
fn the_top_functions_wire_renames_the_value_columns_and_omits_an_absent_baseline() {
    let top = sfsq::profiles::TopFunctions {
        name: vec![2, 4],
        kind: vec![3, 3],
        file: None,
        self_value: vec![7, 0],
        total_value: vec![7, i64::MAX],
        baseline_self: None,
        baseline_total: None,
    };
    let mut with_baseline = top.clone();
    with_baseline.baseline_self = Some(vec![4, 0]);
    with_baseline.baseline_total = Some(vec![4, 13]);
    assert_eq!(
        serde_json::to_value(TopFunctionsWire::from(top)).unwrap(),
        json!({
            "name": [2, 4],
            "kind": [3, 3],
            "self": [7, 0],
            "total": [7, 9223372036854775807i64],
        })
    );
    let v = serde_json::to_value(TopFunctionsWire::from(with_baseline)).unwrap();
    assert_eq!(v["baseline_self"], json!([4, 0]));
    assert_eq!(v["baseline_total"], json!([4, 13]));
}

#[test]
fn the_groups_wire_is_columnar_and_omits_an_absent_baseline() {
    use sfsq::profiles::{Breakdown, OtherGroups};
    let groups = Breakdown {
        values: vec!["a".into(), "".into()],
        total: vec![7, 2],
        rows: vec![3, 1],
        series: vec![vec![7, 0], vec![0, 2]],
        baseline_total: None,
        other: OtherGroups {
            total: 5,
            rows: 2,
            series: vec![1, 4],
            count: 2,
            baseline_total: None,
        },
        truncated: false,
    };
    let mut with_baseline = groups.clone();
    with_baseline.baseline_total = Some(vec![4, 0]);
    with_baseline.other.baseline_total = Some(9);
    with_baseline.truncated = true;
    assert_eq!(
        serde_json::to_value(GroupsWire::new("k".into(), groups)).unwrap(),
        json!({
            "key": "k",
            "values": ["a", ""],
            "total": [7, 2],
            "rows": [3, 1],
            "series": [[7, 0], [0, 2]],
            "other": {"total": 5, "rows": 2, "series": [1, 4], "count": 2},
            "truncated": false,
        })
    );
    let v = serde_json::to_value(GroupsWire::new("k".into(), with_baseline)).unwrap();
    assert_eq!(v["baseline_total"], json!([4, 0]));
    assert_eq!(v["other"]["baseline_total"], 9);
    assert_eq!(v["truncated"], true);
}

#[test]
fn the_focus_wire_holds_two_trees_and_omits_an_absent_baseline() {
    let tree = |baseline: Option<Vec<i64>>| sfsq::profiles::Tree {
        names: vec!["work".into(), "native".into()],
        name: vec![0],
        kind: vec![1],
        file: None,
        parent: vec![-1],
        self_value: vec![3],
        total_value: vec![8],
        baseline_self: baseline.clone(),
        baseline_total: baseline,
    };
    let focus = sfsq::profiles::Focus {
        self_value: 3,
        total_value: 8,
        occurrences: 2,
        baseline_self: None,
        baseline_total: None,
        callers: tree(None),
        callees: tree(None),
    };
    let mut with_baseline = focus.clone();
    with_baseline.baseline_self = Some(1);
    with_baseline.baseline_total = Some(5);
    with_baseline.callees = tree(Some(vec![5]));
    let root = json!({
        "names": ["work", "native"],
        "name": [0],
        "kind": [1],
        "parent": [-1],
        "self": [3],
        "total": [8],
    });
    assert_eq!(
        serde_json::to_value(FocusWire::from(focus)).unwrap(),
        json!({
            "self": 3,
            "total": 8,
            "occurrences": 2,
            "callers": root,
            "callees": root,
        })
    );
    let v = serde_json::to_value(FocusWire::from(with_baseline)).unwrap();
    assert_eq!(v["baseline_self"], 1);
    assert_eq!(v["baseline_total"], 5);
    assert_eq!(v["callees"]["baseline_total"], json!([5]));
}
