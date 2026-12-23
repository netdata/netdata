// SPDX-License-Identifier: GPL-3.0-or-later
//! Request parameters, as Go's net/http, net/url and mime read them.
use super::{Failure, Method, Request};
use crate::frontend::quote::quoted;

/// Other parameters are dropped.
const NAMES: [&str; 14] = [
    "query",
    "time",
    "timeout",
    "lookback_delta",
    "limit",
    "stats",
    "start",
    "end",
    "step",
    "match[]",
    "options",
    "metric",
    "limit_per_metric",
    "tier",
];

#[derive(Default)]
pub(super) struct Form {
    fields: Vec<(&'static str, Vec<u8>)>,
    /// The first malformed part. Prometheus reports it only for `series`.
    pub(super) error: Option<String>,
}

impl Form {
    /// The fields of a POST body come before the ones of the URL.
    pub(super) fn new(request: &Request<'_>) -> Self {
        let mut form = Self::default();
        let mut errors = [None, None, None];
        if request.method == Method::Post && is_form(request.content_type, &mut errors[0]) {
            form.parse(request.body, &mut errors[1]);
        }
        if let Some(question) = request.url.iter().position(|&byte| byte == b'?') {
            form.parse(&request.url[question + 1..], &mut errors[2]);
        }
        form.error = errors.into_iter().flatten().next();
        form
    }

    fn parse(&mut self, input: &[u8], error: &mut Option<String>) {
        for field in input.split(|&byte| byte == b'&') {
            if field.contains(&b';') {
                // It replaces an earlier error, as in net/url.
                *error = Some("invalid semicolon separator in query".into());
                continue;
            }
            let mut parts = field.splitn(2, |&byte| byte == b'=');
            let mut part = || unescape(parts.next().unwrap_or_default(), true);
            match part().and_then(|name| Ok((name, part()?))) {
                Ok((name, value)) => {
                    if let Some(name) = NAMES.into_iter().find(|known| known.as_bytes() == name) {
                        self.fields.push((name, value));
                    }
                }
                Err(escape) => {
                    error.get_or_insert_with(|| format!("invalid URL escape {}", quoted(escape)));
                }
            }
        }
    }

    pub(super) fn all<'a>(&'a self, name: &'a str) -> impl Iterator<Item = &'a [u8]> {
        self.fields
            .iter()
            .filter(move |(field, _)| *field == name)
            .map(|(_, value)| &**value)
    }

    pub(super) fn get(&self, name: &str) -> Option<&[u8]> {
        self.fields
            .iter()
            .find(|(field, _)| *field == name)
            .map(|(_, value)| &**value)
    }

    /// Empty also when the parameter is missing.
    pub(super) fn value(&self, name: &str) -> &[u8] {
        self.get(name).unwrap_or_default()
    }
}

fn hex(byte: u8) -> Option<u8> {
    char::from(byte).to_digit(16).map(|digit| digit as u8)
}

/// Decodes `%` escapes, and `+` in a query string. The error is the malformed escape.
fn unescape(input: &[u8], query: bool) -> Result<Vec<u8>, &[u8]> {
    let mut output = Vec::with_capacity(input.len());
    let mut position = 0;
    while let Some(&byte) = input.get(position) {
        position += 1;
        output.push(match byte {
            b'%' => {
                let digit = |offset| input.get(position + offset).copied().and_then(hex);
                let (Some(high), Some(low)) = (digit(0), digit(1)) else {
                    return Err(&input[position - 1..input.len().min(position + 2)]);
                };
                position += 2;
                high << 4 | low
            }
            b'+' if query => b' ',
            byte => byte,
        });
    }
    Ok(output)
}

/// The label name in the path of `label/<name>/values`.
pub(super) fn label_name(url: &[u8]) -> Result<Vec<u8>, Failure> {
    const MARKER: &[u8] = b"/api/v1/label/";
    let path = url.split(|&byte| byte == b'?').next().unwrap_or_default();
    let name = path
        .windows(MARKER.len())
        .position(|window| window == MARKER)
        .and_then(|marker| path[marker + MARKER.len()..].strip_suffix(b"/values"))
        .filter(|name| !name.contains(&b'/'))
        .ok_or_else(|| Failure::new(404, "not_found", "not found"))?;
    let name = unescape(name, false).map_err(|_| Failure::bad_data("invalid label path escape"))?;
    let name = unescape_name(&name).unwrap_or(name);
    if name.is_empty() || std::str::from_utf8(&name).is_err() {
        return Err(Failure::bad_data(format!(
            "invalid label name: {}",
            quoted(&name)
        )));
    }
    Ok(name)
}

/// The name behind Prometheus's `U__` form, in which `_2e_` is a point and `__` an underscore.
fn unescape_name(name: &[u8]) -> Option<Vec<u8>> {
    let mut rest = name.strip_prefix(b"U__")?;
    let mut output = Vec::with_capacity(rest.len());
    while let Some((&byte, after)) = rest.split_first() {
        rest = after;
        if byte != b'_' {
            output.push(byte);
            continue;
        }
        let end = rest.iter().position(|&byte| byte == b'_')?;
        if end == 0 {
            output.push(b'_');
        } else {
            let digits = rest.get(..end).filter(|digits| digits.len() <= 5)?;
            let mut code = 0;
            for &digit in digits {
                code = code << 4 | u32::from(hex(digit)?);
            }
            let rune = char::from_u32(code)?;
            output.extend_from_slice(rune.encode_utf8(&mut [0; 4]).as_bytes());
        }
        rest = &rest[end + 1..];
    }
    Some(output)
}

/// The first character and its width. None for malformed UTF-8.
fn first(value: &[u8]) -> Option<(char, usize)> {
    let (rune, width) = go_regex::decode_rune(value);
    if rune == 0xfffd && width == 1 {
        return None;
    }
    char::from_u32(rune as u32).map(|rune| (rune, width))
}

fn trim_start(mut value: &[u8]) -> &[u8] {
    while let Some((_, width)) = first(value).filter(|(rune, _)| rune.is_whitespace()) {
        value = &value[width..];
    }
    value
}

fn trim(value: &[u8]) -> &[u8] {
    let value = trim_start(value);
    let (mut position, mut end) = (0, 0);
    while position < value.len() {
        let (rune, width) = first(&value[position..]).unwrap_or(('\u{fffd}', 1));
        position += width;
        if !rune.is_whitespace() {
            end = position;
        }
    }
    &value[..end]
}

fn is_special(byte: u8) -> bool {
    b"()<>@,;:\\\"/[]?=".contains(&byte)
}

fn is_token(byte: u8) -> bool {
    byte.is_ascii_graphic() && !is_special(byte)
}

/// Splits after the longest token, which can be empty.
fn split_token(value: &[u8]) -> (&[u8], &[u8]) {
    let end = value.iter().position(|&byte| !is_token(byte));
    value.split_at(end.unwrap_or(value.len()))
}

/// Go checks the media type after `strings.ToLower`, which makes ASCII letters of these two characters.
fn lowercase(value: &[u8]) -> Vec<u8> {
    let mut output = Vec::with_capacity(value.len());
    let mut position = 0;
    while position < value.len() {
        let width = match first(&value[position..]) {
            Some(('\u{130}', width)) => {
                output.push(b'i');
                width
            }
            Some(('\u{212a}', width)) => {
                output.push(b'k');
                width
            }
            _ => {
                output.push(value[position].to_ascii_lowercase());
                1
            }
        };
        position += width;
    }
    output
}

fn check_media_type(base: &[u8]) -> Result<(), &'static str> {
    let (kind, rest) = split_token(base);
    if kind.is_empty() {
        return Err("mime: no media type");
    }
    if rest.is_empty() {
        return Ok(());
    }
    let Some(rest) = rest.strip_prefix(b"/") else {
        return Err("mime: expected slash after first token");
    };
    let (subtype, rest) = split_token(rest);
    if subtype.is_empty() {
        Err("mime: expected token after slash")
    } else if rest.is_empty() {
        Ok(())
    } else {
        Err("mime: unexpected content after media subtype")
    }
}

/// Whether a body of this type holds form fields. A malformed parameter is an error, but does not change that.
fn is_form(content_type: &[u8], error: &mut Option<String>) -> bool {
    if content_type.is_empty() {
        return false;
    }
    let end = content_type.iter().position(|&byte| byte == b';');
    let (base, mut rest) = content_type.split_at(end.unwrap_or(content_type.len()));
    let base = lowercase(trim(base));
    if let Err(message) = check_media_type(&base) {
        *error = Some(message.into());
        return false;
    }
    let form = base == b"application/x-www-form-urlencoded";
    let mut parameters: Vec<(&[u8], Vec<u8>)> = Vec::new();
    loop {
        rest = trim_start(rest);
        // One semicolon may end the list.
        if rest.is_empty() || rest == b";" {
            return form;
        }
        let Some((name, value, after)) = media_parameter(rest) else {
            if rest
                .strip_prefix(b";")
                .is_some_and(|rest| trim_start(rest).is_empty())
            {
                return form;
            }
            *error = Some("mime: invalid media parameter".into());
            return form;
        };
        if parameters
            .iter()
            .any(|(other, found)| other.eq_ignore_ascii_case(name) && *found != value)
        {
            *error = Some("mime: duplicate parameter name".into());
            return false;
        }
        parameters.push((name, value));
        rest = after;
    }
}

/// `; name=value` or `; name="value"`, and what follows it.
fn media_parameter(value: &[u8]) -> Option<(&[u8], Vec<u8>, &[u8])> {
    let (name, rest) = split_token(trim_start(value.strip_prefix(b";")?));
    let rest = trim_start(trim_start(rest).strip_prefix(b"=")?);
    if name.is_empty() {
        return None;
    }
    let Some(mut rest) = rest.strip_prefix(b"\"") else {
        let (token, rest) = split_token(rest);
        return (!token.is_empty()).then(|| (name, token.to_vec(), rest));
    };
    let mut decoded = Vec::new();
    loop {
        rest = match rest {
            [b'"', after @ ..] => return Some((name, decoded, after)),
            [b'\\', special, after @ ..] if is_special(*special) => {
                decoded.push(*special);
                after
            }
            [] | [b'\r' | b'\n', ..] => return None,
            [byte, after @ ..] => {
                decoded.push(*byte);
                after
            }
        };
    }
}
