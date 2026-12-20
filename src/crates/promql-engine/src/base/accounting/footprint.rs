// SPDX-License-Identifier: GPL-3.0-or-later
//! Private qualification of a request that owns several engine accounting contexts.
use super::{MemoryKind, lock};
use std::{collections::HashMap, io::Write, sync::Mutex};

#[derive(Debug, Default)]
struct State {
    owned: u64,
    regex_estimate: u64,
    regex_estimate_peak: u64,
    pinned: u64,
    pages: HashMap<usize, (u64, u64)>,
    owned_peak: u64,
    combined_peak: u64,
    phase: u32,
    owned_phase: u32,
    combined_phase: u32,
    duplicate_pins: u64,
    max_pages: usize,
    pinned_peak: u64,
    matched_series: u64,
    invalid: bool,
}

impl State {
    fn peaks(&mut self) {
        if self.owned > self.owned_peak {
            self.owned_peak = self.owned;
            self.owned_phase = self.phase;
        }
        if let Some(total) = self.owned.checked_add(self.pinned) {
            if total > self.combined_peak {
                self.combined_peak = total;
                self.combined_phase = self.phase;
            }
        } else {
            self.invalid = true;
        }
    }
}

#[derive(Debug)]
pub(crate) struct Footprint {
    transaction: [u8; 16],
    series_trace: Option<SeriesTrace>,
    state: Mutex<State>,
}
pub(crate) type SeriesTrace = unsafe extern "C" fn(u64, *const std::ffi::c_void) -> u32;
impl Footprint {
    pub(crate) fn new(transaction: [u8; 16], series_trace: Option<SeriesTrace>) -> Self {
        Self {
            transaction,
            series_trace,
            state: Mutex::default(),
        }
    }
    pub(super) fn matched(&self, site: usize, handle: *const std::ffi::c_void) {
        let valid = self.series_trace.is_none_or(|visit| {
            // Only the embedding that owns the opaque provider handle installs this hook.
            !handle.is_null() && unsafe { visit(site as u64, handle) } != 0
        });
        let mut s = lock(&self.state);
        s.matched_series += 1;
        s.invalid |= !valid;
    }
    pub(crate) fn phase(&self, phase: u32) {
        lock(&self.state).phase = phase;
    }
    pub(super) fn ledger(&self, changes: impl IntoIterator<Item = (MemoryKind, u64, u64)>) {
        let mut owned = 0;
        let mut regex = 0;
        for (kind, old, new) in changes {
            let delta = i128::from(new) - i128::from(old);
            match kind {
                MemoryKind::Compiled
                | MemoryKind::Workspace
                | MemoryKind::Result
                | MemoryKind::ProviderHeld
                | MemoryKind::Accounting => owned += delta,
                MemoryKind::RegexEstimate => regex += delta,
                MemoryKind::BorrowedView | MemoryKind::SharedCacheReference => {}
            }
        }
        if owned == 0 && regex == 0 {
            return;
        }
        let mut s = lock(&self.state);
        if let (Ok(new_owned), Ok(new_regex)) = (
            u64::try_from(i128::from(s.owned) + owned),
            u64::try_from(i128::from(s.regex_estimate) + regex),
        ) {
            s.owned = new_owned;
            s.regex_estimate = new_regex;
            s.regex_estimate_peak = s.regex_estimate_peak.max(new_regex);
            s.peaks();
        } else {
            s.invalid = true;
        }
    }
    pub(crate) fn page(&self, key: usize, bytes: u64, acquire: bool) {
        let mut s = lock(&self.state);
        let (previous_bytes, references) = s.pages.get(&key).copied().unwrap_or((bytes, 0));
        // Rotation or growth during a sealed-input run invalidates its footprint.
        if previous_bytes != bytes {
            s.invalid = true;
        }
        if acquire {
            if references == 0 {
                let Some(total) = s.pinned.checked_add(bytes) else {
                    s.invalid = true;
                    return;
                };
                s.pinned = total;
                s.pinned_peak = s.pinned_peak.max(total);
            } else {
                s.duplicate_pins = s.duplicate_pins.saturating_add(1);
            }
            let Some(count) = references.checked_add(1) else {
                s.invalid = true;
                return;
            };
            s.pages.insert(key, (previous_bytes, count));
            s.max_pages = s.max_pages.max(s.pages.len());
        } else if references == 1 {
            s.pages.remove(&key);
            s.pinned -= previous_bytes;
        } else if references > 1 {
            s.pages.insert(key, (previous_bytes, references - 1));
        } else {
            s.invalid = true;
        }
        s.peaks();
    }
}

impl Drop for Footprint {
    fn drop(&mut self) {
        let s = lock(&self.state);
        let id = u128::from_be_bytes(self.transaction);
        let valid = !s.invalid
            && s.owned == 0
            && s.regex_estimate == 0
            && s.pinned == 0
            && s.pages.is_empty();
        // One short write keeps the record together with concurrent native stderr writers.
        let line = format!(
            "PROMQL_FOOTPRINT {{\"transaction\":\"{id:032x}\",\"ownedPeak\":{},\"combinedPeak\":{},\"ownedPeakPhase\":{},\"combinedPeakPhase\":{},\"ownedFinal\":{},\"pinnedFinal\":{},\"maximumDistinctPages\":{},\"pinnedPeak\":{},\"duplicatePins\":{},\"regexEstimatePeak\":{},\"matchedSeries\":{},\"planTrace\":{},\"valid\":{valid}}}\n",
            s.owned_peak,
            s.combined_peak,
            s.owned_phase,
            s.combined_phase,
            s.owned,
            s.pinned,
            s.max_pages,
            s.pinned_peak,
            s.duplicate_pins,
            s.regex_estimate_peak,
            s.matched_series,
            self.series_trace.is_some()
        );
        let _ = std::io::stderr().lock().write_all(line.as_bytes());
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::base::accounting::{EngineAccounting, MemoryLease};
    use std::sync::Arc;

    #[test]
    fn simultaneous_owners_pins_transfers_and_late_release() {
        let observer = Arc::new(Footprint::new([0; 16], None));
        let global = EngineAccounting::default();
        let view = global.observed(observer.clone());
        let parse = view.query();
        let eval = view.query();
        let base = lock(&observer.state).owned;
        let mut source = parse.hold(MemoryKind::Workspace, 100);
        let mut target = parse.hold(MemoryKind::Result, 0);
        MemoryLease::reconcile([(&mut source, 0), (&mut target, 100)]);
        observer.phase(2);
        observer.page(1, 70, true);
        observer.page(1, 70, true);
        let labels = eval.hold(MemoryKind::BorrowedView, 1000);
        let regex = eval.hold(MemoryKind::RegexEstimate, 2048);
        let private_page = eval.hold(MemoryKind::ProviderHeld, 20);
        observer.page(1, 70, false);
        drop(private_page);
        assert_eq!(lock(&observer.state).pinned, 70);
        observer.page(1, 70, false);
        observer.phase(3);
        let late_body = eval.hold(MemoryKind::Result, 80);
        let unrelated = global.query().hold(MemoryKind::Workspace, 1024);
        {
            let s = lock(&observer.state);
            assert_eq!((s.owned_peak, s.combined_peak), (base + 180, base + 190));
            assert_eq!((s.owned_phase, s.combined_phase), (3, 2));
            assert_eq!((s.duplicate_pins, s.max_pages), (1, 1));
            assert_eq!(s.regex_estimate_peak, 2048);
        }
        drop((source, target, labels, regex, parse, eval, unrelated, view));
        std::thread::spawn(move || drop(late_body)).join().unwrap();
        let s = lock(&observer.state);
        assert_eq!((s.owned, s.pinned, s.regex_estimate), (0, 0, 0));
        assert!(!s.invalid);
    }
}
