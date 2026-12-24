// SPDX-License-Identifier: GPL-3.0-or-later
//! The answers of `labels`, `label/<name>/values`, `series` and `metadata`. They read no samples.
use super::{
    Endpoint, Failure, Reading, Request, Store, absolute,
    form::{Form, label_name},
    json::{self, LabelKey, Notes, Writer},
    limit, optional_time,
    parameters::{MAX_TIME, MIN_TIME},
};
use netdata_promql_engine::{
    EngineOptions, Error, ErrorKind, ParserOptions, Selector,
    storage::{Control, LabelsRef, TimeBounds},
    visit_series,
};
use std::{
    collections::{BTreeSet, HashSet},
    ops::ControlFlow,
    rc::Rc,
};

/// The parameters `match[]`.
fn selectors(
    form: &Form,
    parameter: Option<&str>,
    options: ParserOptions,
    control: &Control,
) -> Result<Vec<Selector>, Failure> {
    let bad_data = |failure: Failure| match parameter {
        Some(name) => failure.before(&format!("invalid parameter \"{name}\": ")),
        None => failure,
    };
    let mut selectors = Vec::new();
    for source in form.all("match[]") {
        control.check()?;
        selectors.push(Selector::new(source, options).map_err(|error| bad_data(error.into()))?);
    }
    if selectors.iter().any(|selector| selector.matches(&[])) {
        let message = "match[] must contain at least one non-empty matcher";
        return Err(bad_data(Failure::bad_data(message)));
    }
    Ok(selectors)
}

/// The rows of `series`. One selector keeps the order of the storage, as in Prometheus; several are sorted.
enum SeriesRows {
    Stored(Vec<Rc<[u8]>>, HashSet<Rc<[u8]>>),
    Sorted(BTreeSet<Rc<[u8]>>),
}

impl SeriesRows {
    fn insert(&mut self, row: Rc<[u8]>) {
        match self {
            Self::Stored(rows, known) => {
                if known.insert(row.clone()) {
                    rows.push(row);
                }
            }
            Self::Sorted(rows) => {
                rows.insert(row);
            }
        }
    }

    fn len(&self) -> usize {
        match self {
            Self::Stored(rows, _) => rows.len(),
            Self::Sorted(rows) => rows.len(),
        }
    }

    fn iter(&self) -> Box<dyn Iterator<Item = &[u8]> + '_> {
        match self {
            Self::Stored(rows, _) => Box::new(rows.iter().map(|row| &**row)),
            Self::Sorted(rows) => Box::new(rows.iter().map(|row| &**row)),
        }
    }
}

pub(super) fn labels(
    request: &Request<'_>,
    form: &Form,
    store: &impl Store,
    control: &Control,
    writer: &mut Writer,
) -> Result<(), Failure> {
    let endpoint = request.endpoint;
    let wanted = match endpoint {
        Endpoint::LabelValues => label_name(request.url)?,
        _ => Vec::new(),
    };
    let parameter = (endpoint == Endpoint::Series).then_some("match[]");
    if endpoint == Endpoint::Series {
        if let Some(error) = &form.error {
            return Err(Failure::bad_data(&**error).before("error parsing form values: "));
        }
        if form.get("match[]").is_none() {
            return Err(Failure::bad_data("no match[] parameter provided"));
        }
    }
    let limit = limit(form)?;
    let bounds = TimeBounds {
        start_ms: optional_time(form, "start", MIN_TIME)?.unix_milliseconds(),
        end_ms: optional_time(form, "end", MAX_TIME)?.unix_milliseconds(),
    };
    let options = EngineOptions::from(request.settings).parser;
    let selectors = selectors(form, parameter, options, control)?;
    let reading = Reading {
        absolute: absolute(form)?,
        names_only: wanted == b"__name__",
        may_repeat: endpoint != Endpoint::Series,
        ..Reading::default()
    };
    let provider = store.provider(reading);
    let visit_series = |visit: &mut dyn FnMut(LabelsRef<'_>) -> ControlFlow<()>| {
        visit_series(&provider, &selectors, bounds, control, visit).map_err(|error| {
            // Not the status that it has in a query.
            match error.kind() {
                ErrorKind::Select => Failure::new(500, "internal", error.message()),
                _ => error.into(),
            }
        })
    };

    if endpoint == Endpoint::Series {
        let one = selectors.len() == 1;
        let mut rows = if one {
            SeriesRows::Stored(Vec::new(), HashSet::new())
        } else {
            SeriesRows::Sorted(BTreeSet::new())
        };
        visit_series(&mut |labels| {
            rows.insert(LabelKey::encode(labels).into());
            // One more than the limit is enough to know that the answer is not complete.
            if one && limit != 0 && rows.len() > limit {
                ControlFlow::Break(())
            } else {
                ControlFlow::Continue(())
            }
        })?;
        return write_list(
            writer,
            rows.iter(),
            rows.len(),
            limit,
            control,
            LabelKey::write,
        );
    }

    let mut rows = BTreeSet::<Box<[u8]>>::new();
    visit_series(&mut |labels| {
        for label in labels {
            let row = match endpoint {
                Endpoint::Labels => label.name,
                _ if label.name == wanted => label.value,
                _ => continue,
            };
            if !rows.contains(row) {
                rows.insert(row.into());
            }
        }
        ControlFlow::Continue(())
    })?;
    let values = rows.iter().map(|row| &**row);
    write_list(writer, values, rows.len(), limit, control, |row, text| {
        json::string(text, row)
    })
}

fn write_list<'a>(
    writer: &mut Writer,
    rows: impl Iterator<Item = &'a [u8]>,
    count: usize,
    limit: usize,
    control: &Control,
    write: impl Fn(&[u8], &mut Vec<u8>),
) -> Result<(), Failure> {
    let mut notes = Notes::default();
    let shown = if limit != 0 && limit < count {
        notes.truncated();
        limit
    } else {
        count
    };
    writer
        .text
        .extend_from_slice(b"{\"status\":\"success\",\"data\":[");
    for (index, row) in rows.take(shown).enumerate() {
        if index != 0 {
            writer.text.push(b',');
        }
        writer.room(row.len())?;
        write(row, &mut writer.text);
        writer.step(control)?;
    }
    writer.text.push(b']');
    notes.write(&mut writer.text);
    writer.text.push(b'}');
    Ok(())
}

/// A limit of `metadata`, which has no upper bound and may be negative.
fn description_limit(form: &Form, name: &str) -> Result<Option<i64>, Failure> {
    match form.value(name) {
        b"" => Ok(None),
        value => std::str::from_utf8(value)
            .ok()
            .and_then(|value| value.parse().ok())
            .map(Some)
            .ok_or_else(|| Failure::bad_data(format!("{name} must be a number"))),
    }
}

pub(super) fn metadata(
    form: &Form,
    store: &impl Store,
    control: &Control,
    writer: &mut Writer,
) -> Result<(), Failure> {
    let metrics = description_limit(form, "limit")?;
    let metrics = metrics.map_or(usize::MAX, |limit| {
        usize::try_from(limit).unwrap_or(usize::MAX)
    });
    let per_metric = description_limit(form, "limit_per_metric")?
        .and_then(|limit| usize::try_from(limit).ok())
        .filter(|limit| *limit != 0)
        .unwrap_or(usize::MAX);

    let mut rows = BTreeSet::<[Box<[u8]>; 4]>::new();
    store
        .describe(form.value("metric"), control, &mut |row| {
            if metrics != 0 {
                rows.insert([row.name, row.kind, row.help, row.unit].map(Box::from));
            }
        })
        .map_err(Error::from)?;

    writer
        .text
        .extend_from_slice(b"{\"status\":\"success\",\"data\":{");
    let mut previous = None;
    let (mut names, mut shown) = (0, 0);
    for [name, kind, help, unit] in &rows {
        writer.room(name.len() + kind.len() + help.len() + unit.len())?;
        let text = &mut writer.text;
        if previous != Some(name) {
            if names == metrics {
                break;
            }
            text.extend_from_slice(if names == 0 { b"" } else { b"]," });
            json::string(text, name);
            text.extend_from_slice(b":[");
            previous = Some(name);
            names += 1;
            shown = 0;
        }
        if shown == per_metric {
            continue;
        }
        text.extend_from_slice(if shown == 0 {
            b"{\"type\":"
        } else {
            b",{\"type\":"
        });
        json::string(text, kind);
        text.extend_from_slice(b",\"help\":");
        json::string(text, help);
        text.extend_from_slice(b",\"unit\":");
        json::string(text, unit);
        text.push(b'}');
        shown += 1;
        writer.step(control)?;
    }
    writer
        .text
        .extend_from_slice(if names == 0 { b"}}" } else { b"]}}" });
    control.check()?;
    Ok(())
}
