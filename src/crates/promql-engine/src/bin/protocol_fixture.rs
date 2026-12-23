// SPDX-License-Identifier: GPL-3.0-or-later
//! Synthetic fixture for the parameters, selectors and number texts of the HTTP API.
use netdata_promql_engine::{
    base::accounting::QueryAccounting,
    frontend::{ast::Expr, http},
    storage::{LabelRef, matches_checked, validate_labels},
    testing::{
        fixture_codec::{Error, decoded_bytes, encoded_bytes},
        helper_api::{
            parse_selector, sample_time_text, scalar_time_text, scalar_value_text, value_text,
        },
    },
};
use serde_json::{Value, json};
use std::io::{self, BufRead, Write};

fn error(message: &[u8], position: Option<(usize, usize)>) -> Value {
    let (start, end) = position.unwrap_or_default();
    json!({"message": encoded_bytes(message), "start": start, "end": end, "position_present": u32::from(position.is_some())})
}

/// A time, a duration or a limit: its key in the answer and its value.
fn parameter(op: &str, input: &[u8]) -> Result<(&'static str, Value), Vec<u8>> {
    let account = QueryAccounting::default();
    match op {
        "duration" => http::parse_duration(input, &account).map(|ns| ("duration_ns", json!(ns))),
        "limit" => http::parse_limit(input, &account).map(|n| ("limit", json!(n.to_string()))),
        _ => http::parse_time(input, &account).map(|time| {
            ("timestamp", json!({"unix_seconds": time.unix_seconds, "nanoseconds": time.nanoseconds, "unix_ms": time.unix_milliseconds(), "evaluator_ms": time.evaluator_milliseconds()}))
        }),
    }
}

fn selector(request: &Value, result: &mut Value) -> Result<Vec<Value>, Error> {
    let mut parsed = parse_selector(&decoded_bytes(&request["input"])?);
    if !parsed.errors.is_empty() {
        return Ok(parsed
            .errors
            .iter()
            .map(|value| error(&value.message, Some((value.span.start, value.span.end))))
            .collect());
    }
    let root = parsed.root.ok_or("a selector without a root")?;
    let Expr::Selector(selector) = &mut parsed.arena[root].expression else {
        return Err("not a selector".into());
    };
    let matchers = std::mem::take(&mut selector.matchers);
    let values: Vec<_> = matchers
        .iter()
        .flatten()
        .map(|matcher| json!({"kind": matcher.kind as u32, "name": encoded_bytes(&matcher.name), "value": encoded_bytes(&matcher.value)}))
        .collect();
    result["matchers"] = json!(values);
    result["nonempty"] = json!(!matches_checked(&[], &matchers, None));
    if let Some(sets) = request["labelsets"].as_array() {
        let mut matches = Vec::new();
        for set in sets {
            let inputs = set["labels"].as_array().ok_or("missing probe labels")?;
            let buffers = inputs
                .iter()
                .map(|label| {
                    Ok((
                        decoded_bytes(&label["name"])?,
                        decoded_bytes(&label["value"])?,
                    ))
                })
                .collect::<Result<Vec<_>, Error>>()?;
            let labels: Vec<_> = buffers
                .iter()
                .map(|(name, value)| LabelRef { name, value })
                .collect();
            validate_labels(&labels).map_err(|error| format!("invalid labels: {error:?}"))?;
            let matched = matches_checked(&labels, &matchers, None);
            matches.push(json!({"id": set["id"], "matches": matched}));
        }
        result["labelset_matches"] = json!(matches);
    }
    Ok(Vec::new())
}

fn evaluate(request: &Value) -> Result<Value, Error> {
    let id = request["id"].as_str().ok_or("missing protocol id")?;
    let op = request["op"].as_str().ok_or("missing protocol operation")?;
    let mut result = json!({"id": id, "op": op});
    let mut errors = Vec::new();
    match op {
        "time" | "time_boundary" | "duration" | "limit" => {
            match parameter(op, &decoded_bytes(&request["input"])?) {
                Ok((key, value)) => result[key] = value,
                Err(message) => errors.push(error(&message, None)),
            }
        }
        "sample_float" | "scalar_float" => {
            let bits =
                u64::from_str_radix(request["bits"].as_str().ok_or("missing float bits")?, 16)?;
            let sample = op == "sample_float";
            let text = if sample {
                value_text(f64::from_bits(bits))
            } else {
                scalar_value_text(f64::from_bits(bits))
            };
            result["text"] = json!(encoded_bytes(&text[1..text.len() - 1]));
            let json = if sample {
                text
            } else {
                [b"[0,", &text[..], b"]"].concat()
            };
            result["raw_json"] = json!(encoded_bytes(&json));
        }
        "sample_timestamp" | "scalar_timestamp" => {
            let time = request["time_ms"]
                .as_str()
                .ok_or("missing timestamp")?
                .parse()?;
            let json = if op == "sample_timestamp" {
                sample_time_text(time)
            } else {
                [b"[", &scalar_time_text(time)[..], b",\"1\"]"].concat()
            };
            result["raw_json"] = json!(encoded_bytes(&json));
        }
        "selector" => errors = selector(request, &mut result)?,
        _ => return Err("unknown protocol fixture operation".into()),
    }
    result["success"] = json!(errors.is_empty());
    if !errors.is_empty() {
        result["error_message"] = errors[0]["message"].clone();
        result["errors"] = json!(errors);
    }
    Ok(result)
}

fn main() -> Result<(), Error> {
    let mut output = io::BufWriter::new(io::stdout().lock());
    for line in io::stdin().lock().lines() {
        let request: Value = serde_json::from_str(&line?)?;
        serde_json::to_writer(&mut output, &evaluate(&request)?)?;
        writeln!(output)?;
    }
    output.flush()?;
    Ok(())
}
