// SPDX-License-Identifier: GPL-3.0-or-later
//! Makes the header for the Agent's C code from `src/agent/interface.rs`.
use std::{collections::HashMap, env, fs, path::PathBuf};

const INTERFACE: &str = "src/agent/interface.rs";
/// Where the Agent's build expects the header. Without it, only Cargo's own output directory gets one.
const DIRECTORY: &str = "NETDATA_PROMQL_HEADER_DIR";

/// `TierPlan` is `netdata_promql_tier_plan_t` in C.
fn c_name(name: &str) -> String {
    let mut out = String::from("netdata_promql");
    for letter in name.chars() {
        if letter.is_ascii_uppercase() {
            out.push('_');
        }
        out.push(letter.to_ascii_lowercase());
    }
    out + "_t"
}

fn main() {
    println!("cargo:rerun-if-changed={INTERFACE}");
    println!("cargo:rerun-if-changed=build.rs");
    println!("cargo:rerun-if-env-changed={DIRECTORY}");

    let source = fs::read_to_string(INTERFACE).expect("the interface");
    let rename: HashMap<_, _> = source
        .lines()
        .filter_map(|line| {
            line.strip_prefix("pub struct ")
                .or(line.strip_prefix("pub enum "))
                .or(line.strip_prefix("pub type "))
        })
        .filter_map(|rest| rest.split([' ', ';']).next())
        .map(|name| (name.to_owned(), c_name(name)))
        .collect();

    // cbindgen leaves out the comment of the file, which has the rules for both sides.
    let rules: String = source
        .lines()
        .filter_map(|line| line.strip_prefix("//!"))
        .map(|line| format!("\n//{line}"))
        .collect();

    let config = cbindgen::Config {
        language: cbindgen::Language::C,
        include_guard: Some("NETDATA_PROMQL_H".into()),
        header: Some("// SPDX-License-Identifier: GPL-3.0-or-later".into()),
        autogen_warning: Some(format!(
            "// Made from src/crates/promql-engine/{INTERFACE}. Do not edit.\n//{rules}"
        )),
        usize_is_size_t: true,
        documentation_style: cbindgen::DocumentationStyle::C99,
        line_length: 120,
        export: cbindgen::ExportConfig {
            prefix: Some("NETDATA_PROMQL_".into()),
            rename,
            renaming_overrides_prefixing: true,
            ..Default::default()
        },
        enumeration: cbindgen::EnumConfig {
            rename_variants: cbindgen::RenameRule::QualifiedScreamingSnakeCase,
            ..Default::default()
        },
        ..Default::default()
    };
    let bindings = cbindgen::Builder::new()
        .with_config(config)
        .with_src(INTERFACE)
        .generate()
        .expect("a header from the interface");
    let mut header = Vec::new();
    bindings.write(&mut header);
    // cbindgen puts the whole name of the type before a value: NETDATA_PROMQL_STATUS_T_OK.
    let header = String::from_utf8(header).expect("text").replace("_T_", "_");

    let mut directories = vec![PathBuf::from(env::var_os("OUT_DIR").expect("run by Cargo"))];
    directories.extend(env::var_os(DIRECTORY).map(PathBuf::from));
    for directory in directories {
        // An unchanged header keeps its time, so nothing that includes it is compiled again.
        let path = directory.join("netdata-promql.h");
        if fs::read_to_string(&path).is_ok_and(|current| current == header) {
            continue;
        }
        fs::create_dir_all(&directory).expect("the directory of the header");
        fs::write(path, &header).expect("the header");
    }
}
