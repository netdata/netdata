// SPDX-License-Identifier: GPL-3.0-or-later
//! Makes the C header of a crate from its Rust declarations. For the build scripts of the crates that share functions
//! and types with the Agent's C code.
use std::{
    collections::HashMap,
    env, fs,
    path::{Path, PathBuf},
};

/// Where the Agent's build expects the headers. Without it, only Cargo's own output directory gets them.
pub const DIRECTORY: &str = "NETDATA_RUST_HEADER_DIR";

/// The header of one crate.
pub struct Header<'a> {
    /// The name of the file without `.h`, such as `netdata-agent`.
    pub name: &'a str,
    /// The file with the declarations, relative to the crate. When it is a `mod.rs`, the files of its directory belong
    /// to it. The header starts with the comment of this file (`//!`), because it has the rules for both sides.
    ///
    /// Every function of an `extern "C"` block gets into the header, and every exported one, with the types that they
    /// use. Those types must be `pub`, on a line without indentation. Types of the Agent that Rust passes on are
    /// written as `RRDHOST = struct rrdhost;` on a line of their own (the macro `agent_types!` of `netdata-agent`): the
    /// header then declares them as the Agent does, so a wrong name does not compile.
    pub source: &'a str,
    /// How the C name of each type starts: with `nd_agent`, `HostPin` is `nd_agent_host_pin_t`. Functions keep the name
    /// that they have in Rust.
    pub prefix: &'a str,
    /// The headers that this one includes.
    pub includes: &'a [&'a str],
    /// The types that come from an included header: the name in Rust and the name in C.
    pub known: &'a [(&'a str, &'a str)],
}

/// What the lines of the source say about the names in C.
#[derive(Default)]
struct Names {
    /// The types of the source: the name in Rust and in C.
    own: HashMap<String, String>,
    /// The types of the Agent, and their `typedef` lines.
    agent: Vec<String>,
    typedefs: String,
}

impl Names {
    fn read(&mut self, source: &str, prefix: &str) {
        for line in source.lines() {
            if let Some((name, tag)) = line
                .trim()
                .strip_suffix(';')
                .and_then(|line| line.split_once(" = struct "))
            {
                self.agent.push(name.to_owned());
                self.typedefs += &format!("\ntypedef struct {tag} {name};");
            }
            let declared = ["pub struct ", "pub enum ", "pub type "]
                .iter()
                .find_map(|start| line.strip_prefix(start))
                .and_then(|rest| rest.split([' ', ';', '<']).next());
            if let Some(name) = declared {
                self.own.insert(name.to_owned(), c_name(prefix, name));
            }
        }
    }
}

/// `HostPin` is `nd_agent_host_pin_t` in C.
fn c_name(prefix: &str, name: &str) -> String {
    let mut out = String::from(prefix);
    for letter in name.chars() {
        if letter.is_ascii_uppercase() {
            out.push('_');
        }
        out.push(letter.to_ascii_lowercase());
    }
    out + "_t"
}

fn rust_files(directory: &Path) -> Vec<PathBuf> {
    let entries = fs::read_dir(directory).expect("the directory of the declarations");
    let mut files: Vec<_> = entries
        .map(|entry| entry.expect("a file with declarations").path())
        .filter(|path| path.extension().is_some_and(|extension| extension == "rs"))
        .collect();
    files.sort();
    files
}

impl Header<'_> {
    /// Writes the header. The current directory must be that of the crate, as Cargo has it for a build script.
    pub fn write(&self) {
        let source = Path::new(self.source);
        let watched = match source.parent() {
            Some(directory) if source.ends_with("mod.rs") => directory,
            _ => source,
        };
        println!("cargo:rerun-if-changed={}", watched.display());
        println!("cargo:rerun-if-changed=build.rs");
        println!("cargo:rerun-if-env-changed={DIRECTORY}");

        let owner = env::current_dir().expect("the directory of the crate");
        let owner = owner
            .file_name()
            .expect("the name of the crate's directory");
        let header = self.text(&owner.to_string_lossy());

        let mut directories = vec![PathBuf::from(env::var_os("OUT_DIR").expect("run by Cargo"))];
        directories.extend(env::var_os(DIRECTORY).map(PathBuf::from));
        for directory in directories {
            // An unchanged header keeps its time, so nothing that includes it is compiled again.
            let path = directory.join(format!("{}.h", self.name));
            if fs::read_to_string(&path).is_ok_and(|current| current == header) {
                continue;
            }
            fs::create_dir_all(&directory).expect("the directory of the header");
            fs::write(path, &header).expect("the header");
        }
    }

    /// `owner` is the directory of the crate below `src/crates`.
    fn text(&self, owner: &str) -> String {
        let source = Path::new(self.source);
        let files = match source.parent() {
            Some(directory) if source.ends_with("mod.rs") => rust_files(directory),
            _ => vec![source.into()],
        };
        let mut names = Names::default();
        for file in files {
            let text = fs::read_to_string(file).expect("a file with declarations");
            names.read(&text, self.prefix);
        }

        // cbindgen leaves out the comment of the file.
        let rules: String = fs::read_to_string(source)
            .expect("the file with the rules")
            .lines()
            .filter_map(|line| line.strip_prefix("//!"))
            .map(|line| format!("\n//{line}"))
            .collect();

        let mut rename = names.own.clone();
        rename.extend(names.agent.iter().map(|name| (name.clone(), name.clone())));
        rename.extend(
            self.known
                .iter()
                .map(|(rust, c)| ((*rust).into(), (*c).into())),
        );
        let mut exclude = names.agent;
        exclude.extend(self.known.iter().map(|(rust, _)| (*rust).to_owned()));

        let config = cbindgen::Config {
            language: cbindgen::Language::C,
            include_guard: Some(format!("{}_H", self.name.replace('-', "_").to_uppercase())),
            header: Some("// SPDX-License-Identifier: GPL-3.0-or-later".into()),
            autogen_warning: Some(format!(
                "// Made from src/crates/{owner}/{}. Do not edit.\n//{rules}",
                self.source
            )),
            includes: self.includes.iter().map(|name| (*name).into()).collect(),
            after_includes: (!names.typedefs.is_empty()).then(|| {
                format!(
                    "\n// Types of the Agent, as its own headers declare them.{}",
                    names.typedefs
                )
            }),
            usize_is_size_t: true,
            documentation_style: cbindgen::DocumentationStyle::C99,
            line_length: 120,
            export: cbindgen::ExportConfig {
                prefix: Some(format!("{}_", self.prefix.to_uppercase())),
                rename,
                renaming_overrides_prefixing: true,
                exclude,
                ..Default::default()
            },
            enumeration: cbindgen::EnumConfig {
                rename_variants: cbindgen::RenameRule::QualifiedScreamingSnakeCase,
                ..Default::default()
            },
            ..Default::default()
        };
        let mut header = Vec::new();
        cbindgen::Builder::new()
            .with_config(config)
            .with_src(source)
            .generate()
            .expect("a header from the declarations")
            .write(&mut header);
        let mut header = String::from_utf8(header).expect("text");
        // cbindgen puts the whole name of the type before a value: ND_AGENT_HOST_PIN_T_BUSY.
        for name in names.own.values() {
            let name = name.to_uppercase();
            let short = name.strip_suffix('T').expect("a name that ends with _t");
            header = header.replace(&format!("{name}_"), short);
        }
        header
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const DECLARATIONS: &str = r#"//! The rules.
agent_types! {
    RRDHOST = struct rrdhost;
}

/// What a call did.
#[repr(C)]
pub enum HostPin {
    /// It is held.
    Pinned,
    LoadFailed,
}

unsafe extern "C" {
    /// A value like X_T_Y in a comment stays.
    pub fn area_pin(host: *mut RRDHOST, poll: *const Poll<'_>) -> HostPin;
}
"#;

    #[test]
    fn the_header_has_the_types_and_functions_of_both_sides() {
        let source = env::temp_dir().join(format!("c-header-{}.rs", std::process::id()));
        fs::write(&source, DECLARATIONS).expect("a file for the test");
        let header = Header {
            name: "netdata-area",
            source: source.to_str().expect("a path"),
            prefix: "area",
            includes: &["netdata-agent.h"],
            known: &[("Poll", "nd_agent_poll_t")],
        }
        .text("area");
        fs::remove_file(&source).expect("the file of the test");

        for expected in [
            "#ifndef NETDATA_AREA_H",
            "//\n// The rules.\n",
            "#include \"netdata-agent.h\"",
            "typedef struct rrdhost RRDHOST;",
            "  // It is held.\n  AREA_HOST_PIN_PINNED,\n  AREA_HOST_PIN_LOAD_FAILED,\n} area_host_pin_t;",
            "// A value like X_T_Y in a comment stays.",
            "area_pin(RRDHOST *host, const nd_agent_poll_t *poll);",
        ] {
            assert!(header.contains(expected), "no {expected:?} in:\n{header}");
        }
    }
}
