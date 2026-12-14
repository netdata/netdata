//! Phase timings of a profiles view over a directory of stored profile
//! files: every `.sfst` under it as a sealed source, every `.wal` as a
//! tail. Also times the stored profile types of the whole directory (the
//! `info` listing), and the two optional parts of a view: the pass again
//! with a grouping field, and the focus trees of one function. Reads
//! only; run it on a copy of a live directory.
//!
//! ```text
//! cargo run --release -p sfsq --example profiles_view_timing -- <dir> [seconds] [runs] [group_by]
//! ```
//!
//! `seconds` is the window length counted back from the newest row
//! (default 7200), `runs` how many times the view repeats (default 5; the
//! table reports the fastest run of each phase), `group_by` the grouping
//! field (default `resource.attributes.service.name`). The focus is timed
//! on the function with the largest total among the top functions, the
//! one most stacks hold.

use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::AtomicUsize;
use std::time::{Duration, Instant};

use sfsq::Source;
use sfsq::profiles::{
    DEFAULT_LIMITS, FocusTarget, PROFILE_TYPE_FIELD, ProfileSfstCandidate, ProfileSource,
    ProfileWalTail, Selection, SourceId, TimeWindow, WalCoverage, breakdown, build_focus,
    build_tree, open, stored_types, view, view_by,
};
use tokio_util::sync::CancellationToken;

const NS: i64 = 1_000_000_000;

fn files(dir: &Path, out: &mut Vec<PathBuf>) {
    for entry in std::fs::read_dir(dir)
        .expect("a readable directory")
        .flatten()
    {
        let path = entry.path();
        if path.is_dir() {
            files(&path, out);
        } else if path.extension().is_some_and(|x| x == "sfst" || x == "wal") {
            out.push(path);
        }
    }
}

/// The sources of `paths` and the newest row's timestamp.
fn sources(paths: &[PathBuf]) -> (Vec<ProfileSource>, i64) {
    let mut newest = 0;
    let mut sources = Vec::new();
    for (i, path) in paths.iter().enumerate() {
        if path.extension().is_some_and(|x| x == "sfst") {
            let summary = sfst::read_summary_path(path).expect("a readable sfst");
            newest = newest.max(i64::from(summary.max_timestamp_s) * NS);
            sources.push(ProfileSource::Sfst(ProfileSfstCandidate {
                source_id: SourceId::new(format!("file-{i}")),
                summary,
                source: Source::File(path.clone()),
                coverage: None,
            }));
        } else {
            let len = std::fs::metadata(path).expect("a readable wal").len();
            let range = wal::FrameRange::new(wal::HEADER_SIZE as u64, len);
            let started = Instant::now();
            match ng_index::index_profiles_range(path, range) {
                Ok((summary, bytes)) => {
                    println!(
                        "wal of {len} bytes: {} rows index into {} bytes in {:?}",
                        summary.record_count,
                        bytes.len(),
                        started.elapsed()
                    );
                    newest = newest.max(i64::from(summary.max_timestamp_s) * NS);
                }
                Err(error) => {
                    println!("wal skipped: {error}");
                    continue;
                }
            }
            sources.push(ProfileSource::Tail(ProfileWalTail {
                source_id: SourceId::new(format!("tail-{i}")),
                path: path.clone(),
                coverage: WalCoverage {
                    wal_id: format!("wal-{i}").into(),
                    range,
                },
            }));
        }
    }
    (sources, newest + NS)
}

#[derive(Default)]
struct Phases(Vec<(&'static str, Duration)>);

impl Phases {
    fn time<T>(&mut self, name: &'static str, f: impl FnOnce() -> T) -> T {
        let started = Instant::now();
        let out = f();
        let took = started.elapsed();
        match self.0.iter_mut().find(|(n, _)| *n == name) {
            Some((_, sum)) => *sum += took,
            None => self.0.push((name, took)),
        }
        out
    }

    fn keep_fastest(&mut self, other: Phases) {
        if self.0.is_empty() {
            self.0 = other.0;
            return;
        }
        for ((_, best), (_, took)) in self.0.iter_mut().zip(other.0) {
            *best = (*best).min(took);
        }
    }

    fn print(&self, title: &str) {
        println!("{title}");
        let mut total = Duration::ZERO;
        for (name, took) in &self.0 {
            println!("  {name:<28} {:>10.3} ms", took.as_secs_f64() * 1e3);
            total += *took;
        }
        println!("  {:<28} {:>10.3} ms", "sum", total.as_secs_f64() * 1e3);
    }
}

/// The steps of the engine's per-file read, timed one by one over the
/// sealed files.
fn per_file(paths: &[PathBuf], range: std::ops::Range<i64>, profile_type: &str) -> Phases {
    let mut phases = Phases::default();
    let mut work = sfst::ScanWork::default();
    for path in paths
        .iter()
        .filter(|p| p.extension().is_some_and(|x| x == "sfst"))
    {
        let bytes = phases.time("map and read", || std::fs::read(path).expect("readable"));
        let reader = phases.time("open reader", || sfst::IndexReader::open(&bytes).unwrap());
        let timestamps = phases.time("timestamps", || reader.load_timestamps().unwrap());
        let (lo, hi) = timestamps.window(range.clone());
        if lo >= hi {
            continue;
        }
        let plan = sfst::TracePlan {
            terms: vec![sfst::PlanTerm::tokens(
                PROFILE_TYPE_FIELD,
                vec![profile_type.to_string()],
                Vec::new(),
            )],
        };
        let set = phases.time("compile plan", || {
            reader
                .compile_trace_plan(&plan, (lo, hi), DEFAULT_LIMITS, &mut work)
                .unwrap()
                .unwrap()
        });
        let positions = phases.time("matched positions", || {
            set.matched_in_range(lo, hi, &mut work)
        });
        let values = phases.time("value column", || reader.values().unwrap().0);
        let stack_ids = phases.time("stack id column", || reader.stack_ids().unwrap());
        let by_stack = phases.time("sum by stack", || {
            let mut by_stack = std::collections::HashMap::<u64, i64>::new();
            for &position in &positions {
                *by_stack
                    .entry(stack_ids.get(position as usize).as_u64())
                    .or_default() += values[position as usize];
            }
            by_stack
        });
        let dictionary = phases.time("stack dictionary", || reader.stack_dictionary().unwrap());
        phases.time("stack frame indexes", || {
            let mut frames = 0usize;
            for id in by_stack.keys() {
                frames += dictionary.frame_indexes(*id).map_or(0, <[u32]>::len);
            }
            frames
        });
    }
    phases
}

fn main() {
    let args: Vec<String> = std::env::args().collect();
    let dir = PathBuf::from(args.get(1).expect("usage: <dir> [seconds] [runs]"));
    let seconds: i64 = args.get(2).map_or(7200, |s| s.parse().expect("seconds"));
    let runs: usize = args.get(3).map_or(5, |s| s.parse().expect("runs"));
    let group_by = args
        .get(4)
        .map_or("resource.attributes.service.name", String::as_str);

    let mut paths = Vec::new();
    files(&dir, &mut paths);
    paths.sort();
    let (sources, end) = sources(&paths);
    let window = TimeWindow::new(end - seconds * NS, end).expect("a window");
    let selection = Selection::new(window);
    let grid = sfst::Grid {
        bucket_start_ns: end - seconds * NS,
        bucket_width_ns: seconds * NS / 60,
        num_buckets: 60,
    };
    let cancel = CancellationToken::new();
    let progress = Arc::new(AtomicUsize::new(0));

    let mut best = Phases::default();
    let mut shape = String::new();
    for _ in 0..runs {
        let mut phases = Phases::default();
        let opened = phases.time("open (maps, tail index)", || {
            open(sources.clone(), window, &cancel, &progress).unwrap()
        });
        let data = phases.time("one pass (types, aggregate)", || {
            view(
                &opened,
                &selection,
                None,
                Some(grid),
                DEFAULT_LIMITS,
                &cancel,
            )
            .unwrap()
        });
        let Some(profile_type) = data.profile_type.clone() else {
            println!("no rows in the window");
            return;
        };
        let data = data.aggregate;
        let (tree, top) = phases.time("build tree, top functions", || {
            build_tree(&data, None, 4000, 100)
        });
        let stack_frames: usize = data.stacks.values().map(|s| s.len()).sum();
        let uncut = build_tree(&data, None, usize::MAX, 0).0.len();
        shape = format!(
            "{} sources, type {profile_type:?}: {} rows, {} stacks of {stack_frames} frames \
             ({} distinct), {uncut} tree nodes cut to {}, {} top functions, status {:?}",
            opened.len(),
            data.rows,
            data.by_stack.len(),
            data.frames.len(),
            tree.len(),
            top.len(),
            data.status
        );
        // The optional parts of a view, each beside what it adds to.
        let grouped = phases.time("one pass with group_by", || {
            view_by(
                &opened,
                &selection,
                None,
                Some(group_by),
                Some(grid),
                DEFAULT_LIMITS,
                &cancel,
            )
            .unwrap()
        });
        let groups = grouped.aggregate.groups.expect("the pass grouped");
        let distinct = groups.by_value.len();
        let listed = phases.time("rank groups", || {
            breakdown(groups, None, 10, grid.num_buckets)
        });
        // The function most stacks hold: the largest total.
        let heaviest = (0..top.len()).max_by_key(|&i| top.total_value[i]);
        let focus = heaviest.map(|i| {
            let name = &tree.names[top.name[i] as usize];
            let kind = &tree.names[top.kind[i] as usize];
            phases.time("focus (callers, callees)", || {
                let target = FocusTarget {
                    name,
                    kind,
                    file: None,
                };
                build_focus(&data, None, target, 4000)
            })
        });
        shape += &format!(
            "\ngroups: {distinct} distinct values, {} listed, {} folded, truncated {}",
            listed.values.len(),
            listed.other.count,
            listed.truncated
        );
        if let Some(focus) = focus {
            shape += &format!(
                "\nfocus: in {} stacks, {} caller nodes, {} callee nodes",
                focus.occurrences,
                focus.callers.len(),
                focus.callees.len()
            );
        }
        best.keep_fastest(phases);
    }
    println!("{shape}");
    best.print(&format!("view of {seconds} s, fastest of {runs} runs"));

    let Some(profile_type) = shape.split('"').nth(1).map(str::to_string) else {
        return;
    };
    let mut best = Phases::default();
    for _ in 0..runs {
        best.keep_fastest(per_file(&paths, end - seconds * NS..end, &profile_type));
    }
    best.print("sealed files, step by step (summed over the files)");

    let everything = TimeWindow::new(0, end).expect("a window");
    let mut best = Phases::default();
    let mut listed = String::new();
    for _ in 0..runs {
        let mut phases = Phases::default();
        let opened = phases.time("open (maps, tail index)", || {
            open(sources.clone(), everything, &cancel, &progress).unwrap()
        });
        let stored = phases.time("types from the indexes", || stored_types(&opened, &cancel));
        listed = format!(
            "{} sources hold {} profile types, status {:?}",
            opened.len(),
            stored.types.len(),
            stored.status
        );
        best.keep_fastest(phases);
    }
    println!("{listed}");
    best.print(&format!("stored profile types, fastest of {runs} runs"));
}
