mod contribution;
mod sidecar;
mod store;

use crate::facet_catalog::{
    AutocompleteMatchKind, FACET_ALLOWED_OPTIONS, FACET_FIELD_SPECS, FacetFieldSpec,
    FacetValueKind, facet_field_spec, facet_field_spec_static,
};
use crate::flow::FlowRecord;
use crate::memory_estimation::btree_container_overhead_bytes;
use crate::query::{
    FACET_CACHE_JOURNAL_WINDOW_SIZE, FACET_STATIC_VALUE_LIMIT,
    accumulate_simple_closed_file_facet_values, accumulate_targeted_facet_values,
    facet_field_requires_protocol_scan, virtual_flow_field_dependencies,
};
use anyhow::{Context, Result, bail};
use ipnet::IpNet;
use journal_sdk_core::file::JournalFileMap;
use journal_sdk_registry::FileInfo;
use serde::{Deserialize, Serialize};
use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::hash::Hasher;
use std::mem::size_of;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, RwLock};
use tokio_util::sync::CancellationToken;
use twox_hash::XxHash64;

#[allow(unused_imports)]
pub(crate) use contribution::{
    FacetFileContribution, FacetValueSink, append_record_facet_values,
    facet_contribution_from_flow_fields,
};
pub(crate) use sidecar::sidecar_path;
use sidecar::{delete_sidecar_files, search_sidecar, write_sidecar_files};
use store::{FacetStore, FacetStoreValueRef, PersistedFacetStore};

// Version 7 changes DIRECTION from its unusable numeric store to text. Version
// 6 remains a valid migration source: all compatible fields are retained while
// archived DIRECTION values are rebuilt after listener startup.
const FACET_STATE_VERSION: u32 = 7;
const DIRECTION_MIGRATION_SOURCE_VERSION: u32 = 6;
const FACET_STATE_FILE_NAME: &str = "facet-state.bin";
const FACET_STATE_MAGIC: &[u8; 4] = b"NFFS";
const FACET_STATE_SCHEMA_VERSION: u32 = 1;
const FACET_STATE_HEADER_LEN: usize = 4 + 4 + 8 + 8;
const MAX_FACET_STATE_PAYLOAD_LEN: usize = 128 * 1024 * 1024;
const MAX_FACET_STATE_FILE_LEN: usize = FACET_STATE_HEADER_LEN + MAX_FACET_STATE_PAYLOAD_LEN;
pub(crate) const FACET_AUTOCOMPLETE_LIMIT: usize = 256;
#[cfg(test)]
static FACET_BEFORE_DISK_WRITE_HOOK: Mutex<Option<Arc<dyn Fn(&Path) + Send + Sync>>> =
    Mutex::new(None);

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize, allocative::Allocative)]
pub(crate) struct FacetPublishedField {
    pub(crate) total_values: usize,
    pub(crate) autocomplete: bool,
    pub(crate) values: Vec<String>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, allocative::Allocative)]
pub(crate) struct FacetPublishedSnapshot {
    pub(crate) fields: BTreeMap<String, FacetPublishedField>,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub(crate) struct FacetMemoryBreakdown {
    pub(crate) archived_bytes: u64,
    pub(crate) active_bytes: u64,
    pub(crate) active_contributions_bytes: u64,
    pub(crate) published_bytes: u64,
    pub(crate) archived_path_bytes: u64,
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub(crate) struct FacetCardinalitySnapshot {
    pub(crate) populated_fields: u64,
    pub(crate) total_values: u64,
    pub(crate) exposed_values: u64,
    pub(crate) autocomplete_fields: u64,
}

#[derive(Debug, Clone, Serialize, Deserialize, Default, allocative::Allocative)]
struct PersistedFacetState {
    version: u32,
    indexed_archived_paths: BTreeSet<String>,
    archived_fields: BTreeMap<String, PersistedFacetStore>,
    published: BTreeMap<String, FacetPublishedField>,
}

#[derive(Debug, Clone, allocative::Allocative)]
struct FacetState {
    indexed_archived_paths: BTreeSet<String>,
    archived_fields: BTreeMap<String, FacetStore>,
    active_contributions: BTreeMap<String, FacetFileContribution>,
    published: FacetPublishedSnapshot,
    dirty: bool,
    dirty_generation: u64,
    topology_generation: u64,
    rebuild_archived: bool,
    direction_migration_pending: bool,
}

#[derive(Debug, Clone)]
pub(crate) struct FacetReconcilePlan {
    pub(crate) topology_generation: u64,
    pub(crate) current_archived_paths: BTreeSet<String>,
    pub(crate) current_active_paths: BTreeSet<String>,
    pub(crate) archived_files_to_scan: Vec<FileInfo>,
    pub(crate) active_files_to_scan: Vec<FileInfo>,
    pub(crate) rebuild_archived: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub(crate) enum FacetReconcileOutcome {
    Applied,
    Rejected(FacetReconcileRejection),
}

#[derive(Debug, PartialEq, Eq, thiserror::Error)]
pub(crate) enum FacetReconcileRejection {
    #[error(
        "journal topology generation changed during scan (planned={planned}, current={current})"
    )]
    TopologyChanged { planned: u64, current: u64 },
    #[error("archived facet rebuild became required during scan (planned=false, current=true)")]
    RebuildRequired,
    #[error(
        "previously indexed archived journal {path:?} still exists but was not successfully scanned for the rebuild"
    )]
    ArchivedScanMissing { path: String },
    #[error(
        "retained journal {path:?} exists but is missing from the planned {expected} inventory \
         (planned_as_archived={planned_as_archived}, planned_as_active={planned_as_active}, \
         active_scan_available={active_scan_available})"
    )]
    ExistingPathOmitted {
        path: String,
        expected: &'static str,
        planned_as_archived: bool,
        planned_as_active: bool,
        active_scan_available: bool,
    },
}

pub(crate) struct FacetRuntime {
    state: Mutex<FacetState>,
    persist_lock: Mutex<()>,
    snapshot: Arc<RwLock<Arc<FacetPublishedSnapshot>>>,
    ready: AtomicBool,
    state_path: PathBuf,
    persistence: FacetPersistence,
}

impl journal_sdk_log_writer::LogArtifactSizer for FacetRuntime {
    fn journal_artifact_size(&self, journal_path: &Path) -> journal_sdk_log_writer::Result<u64> {
        sidecar::journal_sidecar_bytes(journal_path)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum FacetPersistence {
    Enabled,
    ReadOnly,
}

impl FacetPersistence {
    fn writes_enabled(self) -> bool {
        matches!(self, Self::Enabled)
    }
}

impl FacetRuntime {
    pub(crate) fn new(base_dir: &Path) -> Self {
        Self::with_persistence(base_dir, FacetPersistence::Enabled)
    }

    pub(crate) fn new_read_only(base_dir: &Path) -> Self {
        Self::with_persistence(base_dir, FacetPersistence::ReadOnly)
    }

    fn with_persistence(base_dir: &Path, persistence: FacetPersistence) -> Self {
        let state_path = base_dir.join(FACET_STATE_FILE_NAME);
        let loaded = load_persisted_state(&state_path);
        let ready = loaded.is_some();
        tracing::info!(
            path = %state_path.display(),
            loaded = ready,
            version = loaded.as_ref().map(|state| state.version),
            indexed_archived_paths = loaded.as_ref().map_or(0, |state| state.indexed_archived_paths.len()),
            "initialized netflow facet cache"
        );
        let state = loaded
            .map(FacetState::from_persisted)
            .unwrap_or_else(FacetState::new);
        let snapshot = Arc::new(RwLock::new(Arc::new(state.published.clone())));

        Self {
            state: Mutex::new(state),
            persist_lock: Mutex::new(()),
            snapshot,
            ready: AtomicBool::new(ready),
            state_path,
            persistence,
        }
    }

    #[cfg_attr(not(test), allow(dead_code))]
    pub(crate) fn is_ready(&self) -> bool {
        self.ready.load(Ordering::Acquire)
    }

    pub(crate) fn direction_migration_pending(&self) -> bool {
        self.state
            .lock()
            .map(|state| state.direction_migration_pending)
            .unwrap_or(false)
    }

    pub(crate) fn snapshot(&self) -> Arc<FacetPublishedSnapshot> {
        self.snapshot
            .read()
            .map(|guard| Arc::clone(&guard))
            .unwrap_or_else(|_| Arc::new(FacetPublishedSnapshot::default()))
    }

    pub(crate) fn cardinality_snapshot(&self) -> FacetCardinalitySnapshot {
        facet_cardinality_from_published(&self.snapshot())
    }

    pub(crate) fn estimated_memory_breakdown(&self) -> FacetMemoryBreakdown {
        let Ok(state) = self.state.lock() else {
            return FacetMemoryBreakdown::default();
        };

        FacetMemoryBreakdown {
            archived_bytes: estimate_store_map_bytes(&state.archived_fields) as u64,
            active_bytes: 0,
            active_contributions_bytes: estimate_active_contribution_map_bytes(
                &state.active_contributions,
            ) as u64,
            published_bytes: estimate_published_snapshot_bytes(&state.published) as u64,
            archived_path_bytes: estimate_archived_path_set_bytes(&state.indexed_archived_paths)
                as u64,
        }
    }

    pub(crate) fn build_reconcile_plan(&self, registry_files: &[FileInfo]) -> FacetReconcilePlan {
        let registry_active_paths = registry_files
            .iter()
            .filter(|file_info| file_info.file.is_active())
            .map(|file_info| file_info.file.path().to_string())
            .collect::<BTreeSet<_>>();
        let Some(state) = self.state.lock().ok() else {
            let current_archived_paths = registry_files
                .iter()
                .filter(|file_info| file_info.file.is_archived())
                .map(|file_info| file_info.file.path().to_string())
                .collect::<BTreeSet<_>>();
            return FacetReconcilePlan {
                topology_generation: 0,
                current_archived_paths,
                current_active_paths: registry_active_paths,
                archived_files_to_scan: registry_files
                    .iter()
                    .filter(|file_info| file_info.file.is_archived())
                    .cloned()
                    .collect(),
                active_files_to_scan: registry_files
                    .iter()
                    .filter(|file_info| file_info.file.is_active())
                    .cloned()
                    .collect(),
                rebuild_archived: true,
            };
        };

        // The writer's non-strict filenames look archived to the registry even
        // while they are active. Lifecycle state is authoritative for those paths.
        let current_active_paths = registry_active_paths
            .into_iter()
            .chain(state.active_contributions.keys().cloned())
            .collect::<BTreeSet<_>>();
        let current_archived_paths = registry_files
            .iter()
            .filter(|file_info| {
                file_info.file.is_archived()
                    && !current_active_paths.contains(file_info.file.path())
            })
            .map(|file_info| file_info.file.path().to_string())
            .collect::<BTreeSet<_>>();
        let rebuild_archived = state.rebuild_archived
            || !state
                .indexed_archived_paths
                .is_subset(&current_archived_paths);
        let archived_files_to_scan = registry_files
            .iter()
            .filter(|file_info| {
                file_info.file.is_archived()
                    && !current_active_paths.contains(file_info.file.path())
                    && (rebuild_archived
                        || !state.indexed_archived_paths.contains(file_info.file.path()))
            })
            .cloned()
            .collect::<Vec<_>>();
        let active_files_to_scan = registry_files
            .iter()
            .filter(|file_info| current_active_paths.contains(file_info.file.path()))
            .cloned()
            .collect::<Vec<_>>();

        FacetReconcilePlan {
            topology_generation: state.topology_generation,
            current_archived_paths,
            current_active_paths,
            archived_files_to_scan,
            active_files_to_scan,
            rebuild_archived,
        }
    }

    pub(crate) fn apply_reconcile_plan(
        &self,
        plan: FacetReconcilePlan,
        archived_scans: BTreeMap<String, FacetFileContribution>,
        active_scans: BTreeMap<String, FacetFileContribution>,
    ) -> Result<FacetReconcileOutcome> {
        let (sidecar_deletes, sidecar_writes, persist_snapshot) = {
            let mut state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            if state.topology_generation != plan.topology_generation {
                return Ok(FacetReconcileOutcome::Rejected(
                    FacetReconcileRejection::TopologyChanged {
                        planned: plan.topology_generation,
                        current: state.topology_generation,
                    },
                ));
            }
            if state.rebuild_archived && !plan.rebuild_archived {
                return Ok(FacetReconcileOutcome::Rejected(
                    FacetReconcileRejection::RebuildRequired,
                ));
            }
            if let Some(reason) =
                reconcile_inventory_rejection(&state, &plan, &archived_scans, &active_scans)?
            {
                return Ok(FacetReconcileOutcome::Rejected(reason));
            }

            let mut sidecar_deletes = Vec::new();
            let mut sidecar_writes = Vec::new();
            let previous_archived_paths = state.indexed_archived_paths.clone();
            let previous_active_paths = state
                .active_contributions
                .keys()
                .cloned()
                .collect::<BTreeSet<_>>();

            let removed_archived = state
                .indexed_archived_paths
                .iter()
                .filter(|path| !plan.current_archived_paths.contains(*path))
                .cloned()
                .collect::<Vec<_>>();
            for path in removed_archived {
                state.indexed_archived_paths.remove(&path);
                if self.persistence.writes_enabled() {
                    sidecar_deletes.push(PathBuf::from(&path));
                }
                state.rebuild_archived = true;
                mark_dirty(&mut state);
            }
            if plan.rebuild_archived {
                state.archived_fields = empty_field_stores();
                state.indexed_archived_paths.clear();
                mark_dirty(&mut state);
            }

            for (path, contribution) in archived_scans {
                merge_global_contribution(&mut state.archived_fields, &contribution);
                if self.persistence.writes_enabled() {
                    sidecar_writes.push((PathBuf::from(&path), contribution.clone()));
                }
                if state.indexed_archived_paths.insert(path) {
                    mark_dirty(&mut state);
                }
            }

            state
                .active_contributions
                .retain(|path, _| plan.current_active_paths.contains(path));
            for (path, contribution) in active_scans {
                if !plan.current_active_paths.contains(&path) {
                    continue;
                }
                match state.active_contributions.entry(path) {
                    std::collections::btree_map::Entry::Occupied(mut entry) => {
                        if entry.get_mut().merge_from(&contribution) {
                            mark_dirty(&mut state);
                        }
                    }
                    std::collections::btree_map::Entry::Vacant(entry) => {
                        entry.insert(contribution);
                        mark_dirty(&mut state);
                    }
                }
            }
            let current_active_paths = state
                .active_contributions
                .keys()
                .cloned()
                .collect::<BTreeSet<_>>();
            if previous_active_paths != current_active_paths {
                mark_dirty(&mut state);
            }

            if previous_archived_paths != state.indexed_archived_paths
                || previous_active_paths != current_active_paths
            {
                mark_topology_changed(&mut state);
            }
            rebuild_published_fields(&mut state);
            state.rebuild_archived = false;

            publish_locked(&self.snapshot, &state);
            let persist_snapshot = self.prepare_persist_snapshot_locked(&mut state)?;
            (sidecar_deletes, sidecar_writes, persist_snapshot)
        };

        for path in sidecar_deletes {
            before_facet_disk_write_for_test(&path);
            delete_sidecar_files(&path);
        }
        for (path, contribution) in sidecar_writes {
            before_facet_disk_write_for_test(&path);
            write_sidecar_files(&path, &contribution)?;
        }
        self.persist_snapshot(persist_snapshot)?;
        self.mark_ready();
        Ok(FacetReconcileOutcome::Applied)
    }

    pub(crate) fn observe_active_contribution(
        &self,
        path: &Path,
        contribution: &FacetFileContribution,
    ) -> Result<()> {
        let Some(path_str) = path.to_str() else {
            return Ok(());
        };

        let mut state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        let changed = apply_active_contribution(&mut state, path_str, contribution);
        if changed {
            mark_dirty(&mut state);
            publish_locked(&self.snapshot, &state);
        }

        Ok(())
    }

    pub(crate) fn observe_active_path_created(&self, path: &Path) -> Result<()> {
        let Some(path_str) = path.to_str() else {
            return Ok(());
        };

        let mut state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        if ensure_active_contribution_entry(&mut state, path_str) {
            mark_topology_changed(&mut state);
        }
        Ok(())
    }

    pub(crate) fn observe_active_record(&self, path: &Path, record: &FlowRecord) -> Result<()> {
        let Some(path_str) = path.to_str() else {
            return Ok(());
        };

        let mut state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        if ensure_active_contribution_entry(&mut state, path_str) {
            mark_topology_changed(&mut state);
        }
        let changed = {
            let mut sink = ActiveContributionSink::new(&mut state, path_str);
            append_record_facet_values(&mut sink, record);
            sink.changed
        };
        if changed {
            mark_dirty(&mut state);
            publish_locked(&self.snapshot, &state);
        }

        Ok(())
    }

    pub(crate) fn observe_rotation(&self, archived_path: &Path, active_path: &Path) -> Result<()> {
        self.finalize_active_path(archived_path, Some(active_path))
    }

    /// The writer finalized a file but has no successor yet, for example on a
    /// full disk. A later `observe_active_path_created` reports the next file.
    pub(crate) fn observe_archived(&self, archived_path: &Path) -> Result<()> {
        self.finalize_active_path(archived_path, None)
    }

    fn finalize_active_path(&self, archived_path: &Path, active_path: Option<&Path>) -> Result<()> {
        let archived_path_str = archived_path.to_string_lossy().to_string();
        let active_path_str = active_path.map(|path| path.to_string_lossy().to_string());
        let (sidecar_write, persist_snapshot) = {
            let mut state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            mark_topology_changed(&mut state);

            let mut contribution = state.active_contributions.remove(&archived_path_str);
            if let Some(active_path_str) = &active_path_str {
                contribution =
                    contribution.or_else(|| state.active_contributions.remove(active_path_str));
                ensure_active_contribution_entry(&mut state, active_path_str);
            }
            if let Some(contribution) = contribution {
                merge_global_contribution(&mut state.archived_fields, &contribution);
                rebuild_published_fields(&mut state);
                let sidecar_write = self
                    .persistence
                    .writes_enabled()
                    .then(|| (archived_path.to_path_buf(), contribution));
                state.indexed_archived_paths.insert(archived_path_str);
                mark_dirty(&mut state);
                publish_locked(&self.snapshot, &state);
                let persist_snapshot = self.prepare_persist_snapshot_locked(&mut state)?;
                (sidecar_write, persist_snapshot)
            } else {
                (None, None)
            }
        };

        if let Some((path, contribution)) = sidecar_write {
            before_facet_disk_write_for_test(&path);
            write_sidecar_files(&path, &contribution)?;
        }
        self.persist_snapshot(persist_snapshot)?;
        Ok(())
    }

    pub(crate) fn observe_deleted_paths(&self, deleted_paths: &[PathBuf]) -> Result<()> {
        let (sidecar_deletes, persist_snapshot) = {
            let mut state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            let mut changed = false;
            let mut sidecar_deletes = Vec::new();
            if !deleted_paths.is_empty() {
                mark_topology_changed(&mut state);
            }

            for path in deleted_paths {
                let Some(path_str) = path.to_str() else {
                    continue;
                };
                if state.active_contributions.remove(path_str).is_some() {
                    changed = true;
                }
                if state.indexed_archived_paths.remove(path_str) {
                    state.rebuild_archived = true;
                    changed = true;
                }
                if self.persistence.writes_enabled() {
                    sidecar_deletes.push(path.clone());
                }
            }

            let persist_snapshot = if changed {
                if !state.rebuild_archived {
                    rebuild_published_fields(&mut state);
                    publish_locked(&self.snapshot, &state);
                }
                mark_dirty(&mut state);
                self.prepare_persist_snapshot_locked(&mut state)?
            } else {
                None
            };
            (sidecar_deletes, persist_snapshot)
        };

        for path in sidecar_deletes {
            before_facet_disk_write_for_test(&path);
            delete_sidecar_files(&path);
        }
        self.persist_snapshot(persist_snapshot)?;
        Ok(())
    }

    pub(crate) fn persist_if_dirty(&self) -> Result<()> {
        let persist_snapshot = {
            let mut state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            self.prepare_persist_snapshot_locked(&mut state)?
        };
        self.persist_snapshot(persist_snapshot)
    }

    /// Refresh only active journals while a compatible v6 archived state waits
    /// for its post-listener DIRECTION migration.
    pub(crate) fn apply_active_scan_before_direction_migration(
        &self,
        active_scans: BTreeMap<String, FacetFileContribution>,
    ) -> Result<()> {
        let mut state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        if !state.direction_migration_pending {
            return Ok(());
        }

        state.active_contributions = active_scans;
        rebuild_published_fields(&mut state);
        mark_dirty(&mut state);
        publish_locked(&self.snapshot, &state);
        Ok(())
    }

    /// Replace only the archived DIRECTION store after proving that the
    /// retained journal set did not change while it was scanned.
    ///
    /// Returns `false` when a concurrent rotation or deletion requires a retry.
    /// Active contributions and every compatible archived field remain intact.
    pub(crate) fn complete_direction_migration(
        &self,
        expected_archived_paths: &BTreeSet<String>,
        archived_scans: BTreeMap<String, FacetFileContribution>,
    ) -> Result<bool> {
        let persist_snapshot = {
            let mut state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            if !state.direction_migration_pending {
                return Ok(true);
            }
            if state.rebuild_archived {
                return Ok(false);
            }
            if state.indexed_archived_paths != *expected_archived_paths
                || archived_scans.len() != expected_archived_paths.len()
                || archived_scans
                    .keys()
                    .any(|path| !expected_archived_paths.contains(path))
            {
                return Ok(false);
            }

            let mut archived_direction = FacetStore::new(FacetValueKind::Text);
            for contribution in archived_scans.into_values() {
                let Some(direction) = contribution.field("DIRECTION") else {
                    continue;
                };
                let _ = archived_direction.merge_from(direction);
            }
            state
                .archived_fields
                .insert("DIRECTION".to_string(), archived_direction);

            state.direction_migration_pending = false;
            rebuild_published_fields(&mut state);
            mark_dirty(&mut state);
            publish_locked(&self.snapshot, &state);
            self.prepare_persist_snapshot_locked(&mut state)?
        };

        self.persist_snapshot(persist_snapshot)?;
        Ok(true)
    }

    pub(crate) fn autocomplete(&self, field: &str, term: &str) -> Result<Vec<String>> {
        let normalized = field.trim().to_ascii_uppercase();
        let Some(spec) = facet_field_spec(&normalized) else {
            return Ok(Vec::new());
        };
        let match_kind = spec.autocomplete_match;

        let (use_sidecars, mut matches, archived_paths) = {
            let state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            let Some(published) = state.published.fields.get(normalized.as_str()) else {
                return Ok(Vec::new());
            };
            let active_matches = active_autocomplete_matches(
                &state.active_contributions,
                normalized.as_str(),
                term,
                match_kind,
            );
            let use_sidecars = spec.uses_sidecar && published.autocomplete;
            let archived_matches = if use_sidecars {
                Vec::new()
            } else {
                state
                    .archived_fields
                    .get(normalized.as_str())
                    .map(|store| {
                        store.autocomplete_matches(term, FACET_AUTOCOMPLETE_LIMIT, match_kind)
                    })
                    .unwrap_or_default()
            };
            let archived_paths = state
                .indexed_archived_paths
                .iter()
                .cloned()
                .collect::<Vec<_>>();
            (
                use_sidecars,
                merge_autocomplete_values(active_matches, archived_matches),
                archived_paths,
            )
        };

        if use_sidecars && matches.len() < FACET_AUTOCOMPLETE_LIMIT {
            let mut missing_sidecar = false;
            for path in &archived_paths {
                let journal_path = Path::new(path);
                if !sidecar_path(journal_path, normalized.as_str()).exists() {
                    missing_sidecar = true;
                    continue;
                }

                let needed = FACET_AUTOCOMPLETE_LIMIT.saturating_sub(matches.len());
                if needed == 0 {
                    break;
                }
                let sidecar_matches =
                    search_sidecar(journal_path, normalized.as_str(), term, needed, match_kind)?;
                matches = merge_autocomplete_values(matches, sidecar_matches);
                if matches.len() >= FACET_AUTOCOMPLETE_LIMIT {
                    break;
                }
            }

            if missing_sidecar && matches.len() < FACET_AUTOCOMPLETE_LIMIT {
                let archived_matches = {
                    let state = self
                        .state
                        .lock()
                        .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
                    state
                        .archived_fields
                        .get(normalized.as_str())
                        .map(|store| {
                            store.autocomplete_matches(term, FACET_AUTOCOMPLETE_LIMIT, match_kind)
                        })
                        .unwrap_or_default()
                };
                matches = merge_autocomplete_values(matches, archived_matches);
            }
        }

        Ok(matches)
    }

    /// Returns per-network presence in the retention-wide typed facet vocabulary.
    /// This path must remain independent of journal and tier scans.
    pub(crate) fn retained_ip_network_presence(
        &self,
        field: &str,
        networks: &[IpNet],
    ) -> Result<Vec<bool>> {
        if networks.is_empty() {
            return Ok(Vec::new());
        }
        let normalized = field.trim().to_ascii_uppercase();
        if !facet_field_spec(&normalized).is_some_and(|spec| spec.kind == FacetValueKind::IpAddr) {
            return Ok(vec![false; networks.len()]);
        }

        let state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        let mut matched = vec![false; networks.len()];
        if let Some(store) = state.archived_fields.get(normalized.as_str()) {
            store.mark_matching_ip_networks(networks, &mut matched);
        }
        for contribution in state.active_contributions.values() {
            if matched.iter().all(|matched| *matched) {
                break;
            }
            if let Some(store) = contribution.field(normalized.as_str()) {
                store.mark_matching_ip_networks(networks, &mut matched);
            }
        }
        Ok(matched)
    }

    /// Active and archived journal paths.
    #[cfg(test)]
    pub(crate) fn tracked_paths(&self) -> (Vec<PathBuf>, Vec<PathBuf>) {
        let state = self.state.lock().expect("lock facet state");
        (
            state
                .active_contributions
                .keys()
                .map(PathBuf::from)
                .collect(),
            state
                .indexed_archived_paths
                .iter()
                .map(PathBuf::from)
                .collect(),
        )
    }

    fn mark_ready(&self) {
        self.ready.store(true, Ordering::Release);
    }

    fn prepare_persist_snapshot_locked(
        &self,
        state: &mut FacetState,
    ) -> Result<Option<FacetPersistSnapshot>> {
        if !state.dirty || state.rebuild_archived || state.direction_migration_pending {
            return Ok(None);
        }
        if !self.persistence.writes_enabled() {
            state.dirty = false;
            return Ok(None);
        }

        Ok(Some(FacetPersistSnapshot {
            generation: state.dirty_generation,
            payload: encode_persisted_facet_state(&persisted_state_from_runtime_state(state))
                .context("failed to serialize facet state")?,
        }))
    }

    fn persist_snapshot(&self, snapshot: Option<FacetPersistSnapshot>) -> Result<()> {
        let Some(snapshot) = snapshot else {
            return Ok(());
        };

        let _persist_guard = self
            .persist_lock
            .lock()
            .map_err(|_| anyhow::anyhow!("facet persistence lock poisoned"))?;
        {
            let state = self
                .state
                .lock()
                .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
            if !state.dirty || state.dirty_generation != snapshot.generation {
                return Ok(());
            }
        }

        persist_state_snapshot(&self.state_path, &snapshot.payload)?;
        let mut state = self
            .state
            .lock()
            .map_err(|_| anyhow::anyhow!("facet runtime lock poisoned"))?;
        if state.dirty && state.dirty_generation == snapshot.generation {
            state.dirty = false;
        }
        Ok(())
    }
}

impl FacetState {
    fn new() -> Self {
        let archived_fields = empty_field_stores();
        Self {
            indexed_archived_paths: BTreeSet::new(),
            published: published_snapshot_from_archived_and_active_contributions(
                &archived_fields,
                &BTreeMap::new(),
            ),
            archived_fields,
            active_contributions: BTreeMap::new(),
            dirty: false,
            dirty_generation: 0,
            topology_generation: 0,
            rebuild_archived: false,
            direction_migration_pending: false,
        }
    }

    fn from_persisted(persisted: PersistedFacetState) -> Self {
        let PersistedFacetState {
            version,
            indexed_archived_paths,
            archived_fields: mut persisted_archived_fields,
            published: mut persisted_published,
        } = persisted;
        let direction_migration_pending = version == DIRECTION_MIGRATION_SOURCE_VERSION;
        if direction_migration_pending {
            persisted_archived_fields.remove("DIRECTION");
            persisted_published.remove("DIRECTION");
        }
        let mut archived_fields = empty_field_stores();
        for (field, saved) in persisted_archived_fields {
            let Some(spec) = facet_field_spec(field.as_str()) else {
                continue;
            };
            archived_fields.insert(
                spec.name.to_string(),
                FacetStore::from_persisted(spec.kind, saved),
            );
        }

        // Published values include active journals, whose contributions are
        // rebuilt immediately after startup. Reuse only internally complete
        // persisted fields, and derive everything else from archived stores so
        // presentation-threshold changes take effect safely after an upgrade.
        let mut published = published_snapshot_from_archived_and_active_contributions(
            &archived_fields,
            &BTreeMap::new(),
        );
        for (field, saved) in persisted_published {
            if facet_field_spec(field.as_str()).is_none() {
                continue;
            }
            let Some(archived) = published.fields.get(field.as_str()) else {
                continue;
            };
            if saved.total_values < archived.total_values {
                continue;
            }

            if saved.total_values > FACET_STATIC_VALUE_LIMIT {
                published.fields.insert(
                    field,
                    FacetPublishedField {
                        total_values: saved.total_values,
                        autocomplete: true,
                        values: Vec::new(),
                    },
                );
                continue;
            }

            let mut values = saved.values;
            values.sort_unstable();
            values.dedup();
            let complete = values.len() == saved.total_values
                && archived
                    .values
                    .iter()
                    .all(|value| values.binary_search(value).is_ok());
            if complete {
                published.fields.insert(
                    field,
                    FacetPublishedField {
                        total_values: saved.total_values,
                        autocomplete: false,
                        values,
                    },
                );
            }
        }

        Self {
            indexed_archived_paths,
            published,
            archived_fields,
            active_contributions: BTreeMap::new(),
            dirty: false,
            dirty_generation: 0,
            topology_generation: 0,
            rebuild_archived: false,
            direction_migration_pending,
        }
    }
}

struct FacetPersistSnapshot {
    generation: u64,
    payload: Vec<u8>,
}

pub(crate) fn scan_registry_file_contribution(
    file_info: &FileInfo,
) -> Result<FacetFileContribution> {
    scan_registry_file_contribution_for_fields(file_info, FACET_ALLOWED_OPTIONS.as_slice())
}

pub(crate) fn scan_registry_file_contribution_for_fields(
    file_info: &FileInfo,
    requested_fields: &[String],
) -> Result<FacetFileContribution> {
    scan_registry_file_contribution_for_fields_with_check(file_info, requested_fields, &mut || {
        Ok(())
    })
}

pub(crate) fn scan_registry_file_contribution_for_fields_cancellable(
    file_info: &FileInfo,
    requested_fields: &[String],
    cancellation: &CancellationToken,
) -> Result<FacetFileContribution> {
    scan_registry_file_contribution_for_fields_with_check(file_info, requested_fields, &mut || {
        if cancellation.is_cancelled() {
            bail!("facet contribution scan cancelled");
        }
        Ok(())
    })
}

fn scan_registry_file_contribution_for_fields_with_check<F>(
    file_info: &FileInfo,
    requested_fields: &[String],
    check_cancelled: &mut F,
) -> Result<FacetFileContribution>
where
    F: FnMut() -> Result<()>,
{
    check_cancelled()?;
    let simple_fields = requested_fields
        .iter()
        .filter(|field| !facet_field_requires_protocol_scan(field))
        .cloned()
        .collect::<Vec<_>>();
    let mut values = BTreeMap::new();
    let file_path = PathBuf::from(file_info.file.path());
    let journal = JournalFileMap::open(&file_info.file, FACET_CACHE_JOURNAL_WINDOW_SIZE)
        .with_context(|| {
            format!(
                "failed to open netflow journal {} for facet contribution scan",
                file_info.file.path()
            )
        })?;
    accumulate_simple_closed_file_facet_values(
        &journal,
        &simple_fields,
        &mut values,
        check_cancelled,
    )
    .with_context(|| {
        format!(
            "failed to enumerate simple facet values from {}",
            file_info.file.path()
        )
    })?;
    if requested_fields.iter().any(|field| field == "ICMPV4") {
        accumulate_targeted_facet_values(
            std::slice::from_ref(&file_path),
            "ICMPV4",
            &[("PROTOCOL".to_string(), "1".to_string())],
            virtual_flow_field_dependencies("ICMPV4"),
            &mut values,
            check_cancelled,
        )
        .with_context(|| {
            format!(
                "failed to enumerate ICMPv4 facet values from {}",
                file_path.display()
            )
        })?;
    }
    if requested_fields.iter().any(|field| field == "ICMPV6") {
        accumulate_targeted_facet_values(
            std::slice::from_ref(&file_path),
            "ICMPV6",
            &[("PROTOCOL".to_string(), "58".to_string())],
            virtual_flow_field_dependencies("ICMPV6"),
            &mut values,
            check_cancelled,
        )
        .with_context(|| {
            format!(
                "failed to enumerate ICMPv6 facet values from {}",
                file_path.display()
            )
        })?;
    }
    Ok(FacetFileContribution::from_scanned_values(values))
}

fn empty_field_stores() -> BTreeMap<String, FacetStore> {
    FACET_FIELD_SPECS
        .iter()
        .map(|spec| (spec.name.to_string(), FacetStore::new(spec.kind)))
        .collect()
}

fn merge_global_contribution(
    fields: &mut BTreeMap<String, FacetStore>,
    contribution: &FacetFileContribution,
) -> bool {
    let mut changed = false;
    for (field, store) in contribution.iter() {
        match fields.entry(field.to_string()) {
            std::collections::btree_map::Entry::Occupied(mut entry) => {
                changed |= entry.get_mut().merge_from(store);
            }
            std::collections::btree_map::Entry::Vacant(entry) => {
                entry.insert(store.clone());
                changed = true;
            }
        }
    }
    changed
}

fn published_snapshot_from_archived_and_active_contributions(
    archived_fields: &BTreeMap<String, FacetStore>,
    active_contributions: &BTreeMap<String, FacetFileContribution>,
) -> FacetPublishedSnapshot {
    let mut fields = BTreeMap::new();

    if active_contributions.is_empty() {
        for spec in FACET_FIELD_SPECS.iter() {
            fields.insert(
                spec.name.to_string(),
                published_field_from_store(archived_fields.get(spec.name)),
            );
        }
        return FacetPublishedSnapshot { fields };
    }

    for spec in FACET_FIELD_SPECS.iter() {
        let mut combined = archived_fields
            .get(spec.name)
            .cloned()
            .unwrap_or_else(|| FacetStore::new(spec.kind));
        for contribution in active_contributions.values() {
            if let Some(active_store) = contribution.field(spec.name) {
                let _ = combined.merge_from(active_store);
            }
        }
        let total_values = combined.len();
        let autocomplete = total_values > FACET_STATIC_VALUE_LIMIT;
        let values = if autocomplete {
            Vec::new()
        } else {
            combined.collect_strings(None)
        };
        fields.insert(
            spec.name.to_string(),
            FacetPublishedField {
                total_values,
                autocomplete,
                values,
            },
        );
    }

    FacetPublishedSnapshot { fields }
}

fn published_field_from_store(store: Option<&FacetStore>) -> FacetPublishedField {
    let total_values = store.map(FacetStore::len).unwrap_or_default();
    let autocomplete = total_values > FACET_STATIC_VALUE_LIMIT;
    let values = if autocomplete {
        Vec::new()
    } else {
        store
            .map(|store| store.collect_strings(None))
            .unwrap_or_default()
    };

    FacetPublishedField {
        total_values,
        autocomplete,
        values,
    }
}

fn rebuild_published_fields(state: &mut FacetState) {
    state.published = published_snapshot_from_archived_and_active_contributions(
        &state.archived_fields,
        &state.active_contributions,
    );
}

fn apply_new_active_value_to_published(
    published: &mut FacetPublishedSnapshot,
    spec: FacetFieldSpec,
    value: FacetStoreValueRef<'_>,
) {
    let entry = published
        .fields
        .entry(spec.name.to_string())
        .or_insert_with(FacetPublishedField::default);

    entry.total_values = entry.total_values.saturating_add(1);
    if entry.total_values > FACET_STATIC_VALUE_LIMIT {
        entry.autocomplete = true;
        entry.values.clear();
        return;
    }

    let rendered = value.render();
    if let Err(index) = entry.values.binary_search(&rendered) {
        entry.values.insert(index, rendered);
    }
}

fn apply_active_contribution(
    state: &mut FacetState,
    path_str: &str,
    contribution: &FacetFileContribution,
) -> bool {
    let mut changed = false;
    if ensure_active_contribution_entry(state, path_str) {
        mark_topology_changed(state);
    }

    for (field, store) in contribution.iter() {
        store.visit_values(|value| {
            changed |= apply_active_value(state, path_str, field, value);
        });
    }

    changed
}

fn ensure_active_contribution_entry(state: &mut FacetState, path_str: &str) -> bool {
    if !state.active_contributions.contains_key(path_str) {
        state
            .active_contributions
            .insert(path_str.to_string(), FacetFileContribution::default());
        return true;
    }
    false
}

fn apply_active_value(
    state: &mut FacetState,
    path_str: &str,
    field: &'static str,
    value: FacetStoreValueRef<'_>,
) -> bool {
    let Some(spec) = facet_field_spec_static(field) else {
        return false;
    };

    if state
        .active_contributions
        .get(path_str)
        .and_then(|entry| entry.field(field))
        .is_some_and(|existing| existing.contains_value_ref(value))
    {
        return false;
    }
    let inserted = state
        .active_contributions
        .get_mut(path_str)
        .expect("active contribution entry should exist")
        .insert_value_spec(spec, value);
    if !inserted {
        return false;
    }
    if state
        .archived_fields
        .get(field)
        .is_some_and(|archived| archived.contains_value_ref(value))
    {
        return false;
    }
    // Archived duplicates already returned; only new active-only values need the cross-path scan.
    if state.active_contributions.len() > 1
        && active_value_exists_elsewhere(&state.active_contributions, path_str, field, value)
    {
        return false;
    }

    apply_new_active_value_to_published(&mut state.published, spec, value);
    true
}

struct ActiveContributionSink<'a> {
    state: &'a mut FacetState,
    path_str: &'a str,
    changed: bool,
}

impl<'a> ActiveContributionSink<'a> {
    fn new(state: &'a mut FacetState, path_str: &'a str) -> Self {
        Self {
            state,
            path_str,
            changed: false,
        }
    }
}

impl FacetValueSink for ActiveContributionSink<'_> {
    fn insert_text_static(&mut self, field: &'static str, value: &str) {
        if value.is_empty() {
            return;
        }
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::Text(value),
        );
    }

    fn insert_u8_static(&mut self, field: &'static str, value: u8) {
        if value == 0 {
            return;
        }
        self.insert_u8_present_static(field, value);
    }

    fn insert_u8_present_static(&mut self, field: &'static str, value: u8) {
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::U8(value),
        );
    }

    fn insert_u16_static(&mut self, field: &'static str, value: u16) {
        if value == 0 {
            return;
        }
        self.insert_u16_present_static(field, value);
    }

    fn insert_u16_present_static(&mut self, field: &'static str, value: u16) {
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::U16(value),
        );
    }

    fn insert_u32_static(&mut self, field: &'static str, value: u32) {
        if value == 0 {
            return;
        }
        self.insert_u32_present_static(field, value);
    }

    fn insert_u32_present_static(&mut self, field: &'static str, value: u32) {
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::U32(value),
        );
    }

    fn insert_u64_present_static(&mut self, field: &'static str, value: u64) {
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::U64(value),
        );
    }

    fn insert_ip_static(&mut self, field: &'static str, value: Option<std::net::IpAddr>) {
        let Some(value) = value else {
            return;
        };
        self.changed |= apply_active_value(
            self.state,
            self.path_str,
            field,
            FacetStoreValueRef::IpAddr(store::PackedIpAddr::from_ip(value)),
        );
    }
}

fn publish_locked(snapshot: &Arc<RwLock<Arc<FacetPublishedSnapshot>>>, state: &FacetState) {
    let published = Arc::new(state.published.clone());
    if let Ok(mut guard) = snapshot.write() {
        *guard = published;
    }
}

fn facet_cardinality_from_published(snapshot: &FacetPublishedSnapshot) -> FacetCardinalitySnapshot {
    let mut counts = FacetCardinalitySnapshot::default();

    for field in snapshot.fields.values() {
        if field.total_values == 0 {
            continue;
        }
        counts.populated_fields = counts.populated_fields.saturating_add(1);
        counts.total_values = counts
            .total_values
            .saturating_add(field.total_values as u64);
        counts.exposed_values = counts
            .exposed_values
            .saturating_add(field.values.len() as u64);
        if field.autocomplete {
            counts.autocomplete_fields = counts.autocomplete_fields.saturating_add(1);
        }
    }

    counts
}

#[cfg(test)]
fn before_facet_disk_write_for_test(path: &Path) {
    let hook = FACET_BEFORE_DISK_WRITE_HOOK
        .lock()
        .expect("facet disk-write hook mutex poisoned")
        .clone();
    if let Some(hook) = hook {
        hook(path);
    }
}

#[cfg(not(test))]
fn before_facet_disk_write_for_test(_path: &Path) {}

fn mark_dirty(state: &mut FacetState) {
    state.dirty = true;
    state.dirty_generation = state.dirty_generation.wrapping_add(1);
}

fn mark_topology_changed(state: &mut FacetState) {
    state.topology_generation = state.topology_generation.wrapping_add(1);
}

fn reconcile_inventory_rejection(
    state: &FacetState,
    plan: &FacetReconcilePlan,
    archived_scans: &BTreeMap<String, FacetFileContribution>,
    active_scans: &BTreeMap<String, FacetFileContribution>,
) -> Result<Option<FacetReconcileRejection>> {
    let omitted_paths = state
        .indexed_archived_paths
        .iter()
        .filter(|path| !plan.current_archived_paths.contains(*path))
        .map(|path| (path, "archived"))
        .chain(
            state
                .active_contributions
                .keys()
                .filter(|path| !plan.current_active_paths.contains(*path))
                .map(|path| (path, "active")),
        );

    for (path, expected) in omitted_paths {
        // Reopened journals can move out of a persisted archived index. Only
        // discard that contribution once a successful active scan replaces it.
        if expected == "archived"
            && plan.rebuild_archived
            && plan.current_active_paths.contains(path)
            && active_scans.contains_key(path)
        {
            continue;
        }
        if Path::new(path)
            .try_exists()
            .with_context(|| format!("failed to verify retained netflow journal path {path}"))?
        {
            return Ok(Some(FacetReconcileRejection::ExistingPathOmitted {
                path: path.clone(),
                expected,
                planned_as_archived: plan.current_archived_paths.contains(path),
                planned_as_active: plan.current_active_paths.contains(path),
                active_scan_available: active_scans.contains_key(path),
            }));
        }
    }
    if plan.rebuild_archived {
        // Rebuilding clears the entire archived store, including contributions
        // unrelated to a reopened active journal. Preserve cached values when
        // an existing archive was skipped rather than actually deleted.
        for path in state
            .indexed_archived_paths
            .intersection(&plan.current_archived_paths)
        {
            if !archived_scans.contains_key(path)
                && Path::new(path).try_exists().with_context(|| {
                    format!("failed to verify cached archived netflow journal path {path}")
                })?
            {
                return Ok(Some(FacetReconcileRejection::ArchivedScanMissing {
                    path: path.clone(),
                }));
            }
        }
    }
    Ok(None)
}

fn persisted_state_from_runtime_state(state: &FacetState) -> PersistedFacetState {
    PersistedFacetState {
        version: FACET_STATE_VERSION,
        indexed_archived_paths: state.indexed_archived_paths.clone(),
        archived_fields: state
            .archived_fields
            .iter()
            .filter(|(_, store)| store.len() > 0)
            .map(|(field, store)| (field.clone(), store.persist()))
            .collect(),
        published: state.published.fields.clone(),
    }
}

fn persist_state_snapshot(state_path: &Path, payload: &[u8]) -> Result<()> {
    before_facet_disk_write_for_test(state_path);
    if let Some(parent) = state_path.parent() {
        fs::create_dir_all(parent).with_context(|| {
            format!(
                "failed to prepare facet state directory {}",
                parent.display()
            )
        })?;
    }

    let tmp_path = state_path.with_extension("bin.tmp");
    fs::write(&tmp_path, payload).with_context(|| {
        format!(
            "failed to write temporary facet state {}",
            tmp_path.display()
        )
    })?;
    fs::rename(&tmp_path, state_path).with_context(|| {
        format!(
            "failed to move temporary facet state {} to {}",
            tmp_path.display(),
            state_path.display()
        )
    })?;
    Ok(())
}

fn facet_state_xxhash64(data: &[u8]) -> u64 {
    let mut hasher = XxHash64::default();
    hasher.write(data);
    hasher.finish()
}

fn encode_persisted_facet_state(persisted: &PersistedFacetState) -> Result<Vec<u8>> {
    let payload = rmp_serde::to_vec_named(persisted)?;
    if payload.len() > MAX_FACET_STATE_PAYLOAD_LEN {
        bail!(
            "facet state payload exceeds limit (max {} bytes, got {})",
            MAX_FACET_STATE_PAYLOAD_LEN,
            payload.len()
        );
    }

    let payload_hash = facet_state_xxhash64(&payload);
    let payload_len = payload.len() as u64;
    let mut out = Vec::with_capacity(FACET_STATE_HEADER_LEN + payload.len());
    out.extend_from_slice(FACET_STATE_MAGIC);
    out.extend_from_slice(&FACET_STATE_SCHEMA_VERSION.to_le_bytes());
    out.extend_from_slice(&payload_hash.to_le_bytes());
    out.extend_from_slice(&payload_len.to_le_bytes());
    out.extend_from_slice(&payload);
    Ok(out)
}

fn estimate_store_map_bytes(fields: &BTreeMap<String, FacetStore>) -> usize {
    btree_container_overhead_bytes(fields.len())
        + fields
            .iter()
            .map(|(field, store)| {
                field.capacity()
                    + size_of::<String>()
                    + size_of::<FacetStore>()
                    + store.estimated_heap_bytes()
            })
            .sum::<usize>()
}

fn active_autocomplete_matches(
    active_contributions: &BTreeMap<String, FacetFileContribution>,
    field: &str,
    term: &str,
    match_kind: AutocompleteMatchKind,
) -> Vec<String> {
    let mut matches = Vec::new();
    for contribution in active_contributions.values() {
        let Some(store) = contribution.field(field) else {
            continue;
        };
        matches = merge_autocomplete_values(
            matches,
            store.autocomplete_matches(term, FACET_AUTOCOMPLETE_LIMIT, match_kind),
        );
        if matches.len() >= FACET_AUTOCOMPLETE_LIMIT {
            break;
        }
    }
    matches
}

fn active_value_exists_elsewhere(
    active_contributions: &BTreeMap<String, FacetFileContribution>,
    current_path: &str,
    field: &str,
    value: FacetStoreValueRef<'_>,
) -> bool {
    active_contributions
        .iter()
        .filter(|(path, _)| path.as_str() != current_path)
        .filter_map(|(_, contribution)| contribution.field(field))
        .any(|store| store.contains_value_ref(value))
}

fn estimate_active_contribution_map_bytes(
    contributions: &BTreeMap<String, FacetFileContribution>,
) -> usize {
    btree_container_overhead_bytes(contributions.len())
        + contributions
            .iter()
            .map(|(path, contribution)| {
                path.capacity()
                    + size_of::<String>()
                    + size_of::<FacetFileContribution>()
                    + contribution.estimated_heap_bytes()
            })
            .sum::<usize>()
}

fn estimate_archived_path_set_bytes(paths: &BTreeSet<String>) -> usize {
    btree_container_overhead_bytes(paths.len())
        + paths
            .iter()
            .map(|path| path.capacity() + size_of::<String>())
            .sum::<usize>()
}

fn estimate_published_snapshot_bytes(snapshot: &FacetPublishedSnapshot) -> usize {
    btree_container_overhead_bytes(snapshot.fields.len())
        + snapshot
            .fields
            .iter()
            .map(|(field, published)| {
                field.capacity()
                    + size_of::<String>()
                    + size_of::<FacetPublishedField>()
                    + published.values.capacity() * size_of::<String>()
                    + published
                        .values
                        .iter()
                        .map(|value| value.capacity())
                        .sum::<usize>()
            })
            .sum::<usize>()
}

fn load_persisted_state(state_path: &Path) -> Option<PersistedFacetState> {
    let file_len = match fs::metadata(state_path) {
        Ok(metadata) => metadata.len(),
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return None,
        Err(err) => {
            tracing::warn!(
                "failed to stat persisted netflow facet state {}: {}",
                state_path.display(),
                err
            );
            return None;
        }
    };
    if file_len > MAX_FACET_STATE_FILE_LEN as u64 {
        tracing::warn!(
            "skipping oversized persisted netflow facet state {} (max {} bytes, got {})",
            state_path.display(),
            MAX_FACET_STATE_FILE_LEN,
            file_len
        );
        return None;
    }
    let data = match fs::read(state_path) {
        Ok(data) => data,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return None,
        Err(err) => {
            tracing::warn!(
                "failed to read persisted netflow facet state {}: {}",
                state_path.display(),
                err
            );
            return None;
        }
    };
    let persisted = match decode_persisted_facet_state(&data) {
        Ok(persisted) => persisted,
        Err(err) => {
            tracing::warn!(
                "failed to decode persisted netflow facet state {}: {}",
                state_path.display(),
                err
            );
            return None;
        }
    };
    if !matches!(
        persisted.version,
        FACET_STATE_VERSION | DIRECTION_MIGRATION_SOURCE_VERSION
    ) {
        tracing::warn!(
            "ignoring persisted netflow facet state {} due to version mismatch {} != {}",
            state_path.display(),
            persisted.version,
            FACET_STATE_VERSION
        );
        return None;
    }
    if persisted.version == DIRECTION_MIGRATION_SOURCE_VERSION {
        tracing::info!(
            "loaded netflow facet state version {} for background DIRECTION migration to version {}",
            persisted.version,
            FACET_STATE_VERSION
        );
    }
    Some(persisted)
}

fn decode_persisted_facet_state(data: &[u8]) -> Result<PersistedFacetState> {
    if data.len() < FACET_STATE_HEADER_LEN {
        bail!("truncated netflow facet state header");
    }
    if &data[..4] != FACET_STATE_MAGIC {
        bail!("invalid netflow facet state magic");
    }

    let version = u32::from_le_bytes(data[4..8].try_into().unwrap());
    if version != FACET_STATE_SCHEMA_VERSION {
        bail!(
            "unsupported netflow facet state schema version {} (expected {})",
            version,
            FACET_STATE_SCHEMA_VERSION
        );
    }

    let expected_hash = u64::from_le_bytes(data[8..16].try_into().unwrap());
    let payload_len = u64::from_le_bytes(data[16..24].try_into().unwrap());
    let payload_len = usize::try_from(payload_len)
        .context("netflow facet state payload length overflows usize")?;
    if payload_len > MAX_FACET_STATE_PAYLOAD_LEN {
        bail!(
            "netflow facet state payload exceeds limit (max {} bytes, got {})",
            MAX_FACET_STATE_PAYLOAD_LEN,
            payload_len
        );
    }

    let payload = &data[FACET_STATE_HEADER_LEN..];
    if payload.len() != payload_len {
        bail!(
            "netflow facet state payload length mismatch (header {}, actual {})",
            payload_len,
            payload.len()
        );
    }

    let actual_hash = facet_state_xxhash64(payload);
    if actual_hash != expected_hash {
        bail!(
            "netflow facet state payload hash mismatch (expected {}, got {})",
            expected_hash,
            actual_hash
        );
    }

    rmp_serde::from_slice(payload).context("failed to decode netflow facet state payload")
}

fn merge_autocomplete_values(left: Vec<String>, right: Vec<String>) -> Vec<String> {
    let mut merged = left.into_iter().collect::<BTreeSet<_>>();
    merged.extend(right);
    let mut out = merged.into_iter().collect::<Vec<_>>();
    out.truncate(FACET_AUTOCOMPLETE_LIMIT);
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::flow::{FlowDirection, FlowFields};
    use allocative::size_of_unique_allocated_data;
    use journal_sdk_core::file::{JournalState, Mmap};
    use journal_sdk_core::repository::File as JournalRepositoryFile;
    use journal_sdk_core::{JournalFile, JournalFileOptions, JournalWriter};
    use journal_sdk_registry::TimeRange;
    use std::cell::Cell;
    use std::sync::Arc;
    use std::sync::MutexGuard;
    use std::sync::atomic::{AtomicUsize, Ordering};

    static FACET_DISK_WRITE_HOOK_TEST_LOCK: Mutex<()> = Mutex::new(());

    struct FacetDiskWriteHookGuard {
        _lock: MutexGuard<'static, ()>,
    }

    impl Drop for FacetDiskWriteHookGuard {
        fn drop(&mut self) {
            *FACET_BEFORE_DISK_WRITE_HOOK
                .lock()
                .expect("facet disk-write hook mutex poisoned") = None;
        }
    }

    fn install_facet_disk_write_hook(
        hook: Arc<dyn Fn(&Path) + Send + Sync>,
    ) -> FacetDiskWriteHookGuard {
        let lock = FACET_DISK_WRITE_HOOK_TEST_LOCK
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());
        *FACET_BEFORE_DISK_WRITE_HOOK
            .lock()
            .expect("facet disk-write hook mutex poisoned") = Some(hook);
        FacetDiskWriteHookGuard { _lock: lock }
    }

    fn fields_with_protocol(protocol: &str) -> FlowFields {
        let mut fields = FlowFields::new();
        fields.insert("PROTOCOL", protocol.to_string());
        fields
    }

    fn write_archived_fragment_journal(base_dir: &Path, fragment_ids: &[u32]) -> FileInfo {
        let machine_dir = base_dir.join("11111111-1111-1111-1111-111111111111");
        fs::create_dir_all(&machine_dir).expect("create journal machine directory");
        let path = machine_dir.join(
            "system@22222222222222222222222222222222-0000000000000001-00000000000f4240.journal",
        );
        let repository_file =
            JournalRepositoryFile::from_path(&path).expect("parse archived journal path");
        let test_uuid = |seed: u8| uuid::Uuid::from_bytes([seed; 16]);
        let mut journal_file = JournalFile::create(
            &repository_file,
            JournalFileOptions::new(test_uuid(1), test_uuid(2), test_uuid(3)),
        )
        .expect("create archived fragment journal");
        let mut writer = JournalWriter::new(&mut journal_file, 1, test_uuid(4))
            .expect("create archived fragment journal writer");
        let mut encoded = Vec::new();
        let mut fields = Vec::new();
        let mut value_starts = Vec::new();

        for (index, fragment_id) in fragment_ids.iter().copied().enumerate() {
            let record = FlowRecord {
                flow_version: "netflow9",
                protocol: 17,
                ip_fragment_id: fragment_id,
                ..FlowRecord::default()
            };
            record.encode_to_journal_buf(&mut encoded, &mut fields, &mut value_starts);
            let realtime_usec = 1_000_000 + index as u64;
            let source_realtime = format!("_SOURCE_REALTIME_TIMESTAMP={realtime_usec}");
            let mut payloads = fields
                .iter()
                .map(|field| &encoded[field.clone()])
                .collect::<Vec<_>>();
            payloads.push(source_realtime.as_bytes());
            writer
                .add_entry(
                    &mut journal_file,
                    &payloads,
                    realtime_usec,
                    1 + index as u64,
                )
                .expect("write archived fragment journal entry");
        }
        drop(writer);
        journal_file.journal_header_mut().state = JournalState::Archived as u8;
        journal_file
            .sync()
            .expect("sync archived fragment journal state");
        drop(journal_file);

        FileInfo {
            file: journal_sdk_registry::repository::File::from_path(&path)
                .expect("parse archived registry path"),
            time_range: TimeRange::Unknown,
        }
    }

    fn write_archived_direction_journal(base_dir: &Path, directions: &[FlowDirection]) -> FileInfo {
        let machine_dir = base_dir.join("11111111-1111-1111-1111-111111111111");
        fs::create_dir_all(&machine_dir).expect("create journal machine directory");
        let path = machine_dir.join(
            "system@33333333333333333333333333333333-0000000000000001-00000000000f4240.journal",
        );
        let repository_file =
            JournalRepositoryFile::from_path(&path).expect("parse archived journal path");
        let test_uuid = |seed: u8| uuid::Uuid::from_bytes([seed; 16]);
        let mut journal_file = JournalFile::create(
            &repository_file,
            JournalFileOptions::new(test_uuid(1), test_uuid(2), test_uuid(3)),
        )
        .expect("create archived direction journal");
        let mut writer = JournalWriter::new(&mut journal_file, 1, test_uuid(4))
            .expect("create archived direction journal writer");
        let mut encoded = Vec::new();
        let mut fields = Vec::new();
        let mut value_starts = Vec::new();

        for (index, direction) in directions.iter().copied().enumerate() {
            let mut record = FlowRecord {
                flow_version: "netflow9",
                protocol: 17,
                ..FlowRecord::default()
            };
            record.set_direction(direction);
            record.encode_to_journal_buf(&mut encoded, &mut fields, &mut value_starts);
            let realtime_usec = 1_000_000 + index as u64;
            let source_realtime = format!("_SOURCE_REALTIME_TIMESTAMP={realtime_usec}");
            let mut payloads = fields
                .iter()
                .map(|field| &encoded[field.clone()])
                .collect::<Vec<_>>();
            payloads.push(source_realtime.as_bytes());
            writer
                .add_entry(
                    &mut journal_file,
                    &payloads,
                    realtime_usec,
                    1 + index as u64,
                )
                .expect("write archived direction journal entry");
        }
        drop(writer);
        journal_file.journal_header_mut().state = JournalState::Archived as u8;
        journal_file
            .sync()
            .expect("sync archived direction journal state");
        drop(journal_file);

        FileInfo {
            file: journal_sdk_registry::repository::File::from_path(&path)
                .expect("parse archived registry path"),
            time_range: TimeRange::Unknown,
        }
    }

    #[test]
    fn archived_facet_scan_checks_cancellation_inside_a_journal() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let file_info = write_archived_direction_journal(
            tmp.path(),
            &[FlowDirection::Ingress, FlowDirection::Egress],
        );
        let checks = Cell::new(0);

        let err = scan_registry_file_contribution_for_fields_with_check(
            &file_info,
            &["DIRECTION".to_string()],
            &mut || {
                let next = checks.get() + 1;
                checks.set(next);
                if next >= 4 {
                    bail!("test cancellation");
                }
                Ok(())
            },
        )
        .expect_err("the scan should stop between field data objects");

        assert_eq!(checks.get(), 4);
        assert!(
            format!("{err:#}").contains("test cancellation"),
            "the cancellation error should escape the journal scan: {err:#}"
        );
    }

    #[test]
    fn runtime_rebuilds_global_values_after_archived_deletion() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let retained = facet_contribution_from_flow_fields(&fields_with_protocol("17"));
        let first = facet_contribution_from_flow_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_contribution(Path::new("/tmp/flows-a.journal"), &first)
            .expect("observe first contribution");
        runtime
            .observe_active_contribution(Path::new("/tmp/flows-b.journal"), &retained)
            .expect("observe second contribution");
        runtime
            .observe_rotation(
                Path::new("/tmp/flows-a.journal"),
                Path::new("/tmp/flows-a-next.journal"),
            )
            .expect("rotate first file");
        runtime
            .observe_deleted_paths(&[PathBuf::from("/tmp/flows-a.journal")])
            .expect("delete first file");
        let topology_generation = runtime
            .state
            .lock()
            .expect("lock facet state")
            .topology_generation;
        runtime
            .apply_reconcile_plan(
                FacetReconcilePlan {
                    topology_generation,
                    current_archived_paths: BTreeSet::new(),
                    current_active_paths: BTreeSet::from([String::from("/tmp/flows-b.journal")]),
                    archived_files_to_scan: Vec::new(),
                    active_files_to_scan: Vec::new(),
                    rebuild_archived: true,
                },
                BTreeMap::new(),
                BTreeMap::from([(String::from("/tmp/flows-b.journal"), retained)]),
            )
            .expect("rebuild after deletion");

        let snapshot = runtime.snapshot();
        let protocol = snapshot.fields.get("PROTOCOL").expect("protocol field");
        assert_eq!(protocol.total_values, 1);
        assert!(
            !protocol.autocomplete,
            "small protocol domains should stay inline"
        );
    }

    #[test]
    fn reconcile_merges_scanned_active_values_with_live_updates() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join("flows-active.journal");
        let active_path_str = active_path.to_string_lossy().to_string();
        let scanned = facet_contribution_from_flow_fields(&fields_with_protocol("6"));
        let live = facet_contribution_from_flow_fields(&fields_with_protocol("17"));
        runtime
            .observe_active_path_created(&active_path)
            .expect("observe active path before reconcile scan");
        let topology_generation = runtime
            .state
            .lock()
            .expect("lock facet state")
            .topology_generation;
        let plan = FacetReconcilePlan {
            topology_generation,
            current_archived_paths: BTreeSet::new(),
            current_active_paths: BTreeSet::from([active_path_str.clone()]),
            archived_files_to_scan: Vec::new(),
            active_files_to_scan: Vec::new(),
            rebuild_archived: false,
        };

        runtime
            .observe_active_contribution(&active_path, &live)
            .expect("observe live update during reconcile scan");
        assert_eq!(
            runtime
                .apply_reconcile_plan(
                    plan,
                    BTreeMap::new(),
                    BTreeMap::from([(active_path_str, scanned)]),
                )
                .expect("apply current reconcile plan"),
            FacetReconcileOutcome::Applied
        );

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .values,
            vec!["6".to_string(), "17".to_string()],
            "a scan result must merge with values received while the scan was running"
        );
    }

    #[test]
    fn reconcile_rejects_a_plan_that_predates_a_new_active_path() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let stale_plan = runtime.build_reconcile_plan(&[]);
        let active_path = tmp.path().join("flows-created-during-scan.journal");
        let live = facet_contribution_from_flow_fields(&fields_with_protocol("17"));

        runtime
            .observe_active_path_created(&active_path)
            .expect("observe active path created during reconcile scan");
        runtime
            .observe_active_contribution(&active_path, &live)
            .expect("observe first live contribution");
        assert!(matches!(
            runtime
                .apply_reconcile_plan(stale_plan, BTreeMap::new(), BTreeMap::new())
                .expect("reject stale reconcile plan"),
            FacetReconcileOutcome::Rejected(FacetReconcileRejection::TopologyChanged { .. })
        ));

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .values,
            vec!["17".to_string()],
            "a stale scan must not remove a newly created active path"
        );
    }

    #[test]
    fn reconcile_reports_new_rebuild_requirement_without_changing_state() {
        let tmp = tempfile::tempdir().expect("create backend");
        let runtime = FacetRuntime::new(tmp.path());
        let plan = runtime.build_reconcile_plan(&[]);
        runtime.state.lock().unwrap().rebuild_archived = true;
        let outcome = runtime
            .apply_reconcile_plan(plan, BTreeMap::new(), BTreeMap::new())
            .unwrap();
        assert_eq!(
            outcome,
            FacetReconcileOutcome::Rejected(FacetReconcileRejection::RebuildRequired)
        );
        assert!(runtime.state.lock().unwrap().rebuild_archived);
        let message = FacetReconcileRejection::RebuildRequired.to_string();
        assert!(message.contains("planned=false, current=true"));
    }

    #[test]
    fn reconcile_reports_existing_path_missing_from_inventory() {
        for expected in ["archived", "active"] {
            let tmp = tempfile::tempdir().expect("create backend");
            let runtime = FacetRuntime::new(tmp.path());
            let path = tmp.path().join("system.journal");
            fs::File::create(&path).unwrap();
            let path_str = path.to_str().unwrap().to_string();
            {
                let mut state = runtime.state.lock().unwrap();
                if expected == "archived" {
                    state.indexed_archived_paths.insert(path_str.clone());
                } else {
                    state
                        .active_contributions
                        .insert(path_str.clone(), FacetFileContribution::default());
                }
            }
            let mut plan = runtime.build_reconcile_plan(&[]);
            plan.current_active_paths.clear();
            let outcome = runtime
                .apply_reconcile_plan(plan, BTreeMap::new(), BTreeMap::new())
                .unwrap();
            let reason = FacetReconcileRejection::ExistingPathOmitted {
                path: path_str.clone(),
                expected,
                planned_as_archived: false,
                planned_as_active: false,
                active_scan_available: false,
            };
            assert!(reason.to_string().contains(&path_str));
            assert!(reason.to_string().contains(expected));
            assert_eq!(outcome, FacetReconcileOutcome::Rejected(reason));
        }
    }

    #[test]
    fn reconcile_preserves_archived_values_until_reopened_active_journal_is_scanned() {
        let tmp = tempfile::tempdir().expect("create backend");
        let runtime = FacetRuntime::new(tmp.path());
        let path = tmp.path().join("system.journal");
        fs::File::create(&path).expect("create retained path");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("6"));
        runtime
            .observe_active_contribution(&path, &contribution)
            .unwrap();
        runtime
            .observe_rotation(&path, &tmp.path().join("next.journal"))
            .unwrap();
        runtime.observe_active_path_created(&path).unwrap();
        let plan = runtime.build_reconcile_plan(&[]);
        assert!(plan.rebuild_archived);
        assert!(plan.current_active_paths.contains(path.to_str().unwrap()));
        let cached = fs::read(&runtime.state_path).unwrap();
        assert_eq!(
            runtime
                .apply_reconcile_plan(plan, BTreeMap::new(), BTreeMap::new())
                .unwrap(),
            FacetReconcileOutcome::Rejected(FacetReconcileRejection::ExistingPathOmitted {
                path: path.to_str().unwrap().to_string(),
                expected: "archived",
                planned_as_archived: false,
                planned_as_active: true,
                active_scan_available: false,
            }),
        );
        assert_eq!(runtime.snapshot().fields["PROTOCOL"].values, vec!["6"]);
        assert_eq!(fs::read(&runtime.state_path).unwrap(), cached);
        assert!(
            runtime
                .state
                .lock()
                .unwrap()
                .indexed_archived_paths
                .contains(path.to_str().unwrap())
        );
    }

    #[test]
    fn active_transition_preserves_other_cached_archives_until_scanned_or_deleted() {
        for other_exists in [true, false] {
            let tmp = tempfile::tempdir().expect("create backend");
            let runtime = FacetRuntime::new(tmp.path());
            let active_path = tmp.path().join("system.journal");
            let other_path = tmp.path().join(
                "system@22222222222222222222222222222222-0000000000000001-00000000000f4240.journal",
            );
            fs::File::create(&active_path).unwrap();
            if other_exists {
                fs::File::create(&other_path).unwrap();
            }
            let mut active_fields = fields_with_protocol("6");
            active_fields.insert("SRC_ADDR", "192.0.2.1".into());
            let active = facet_contribution_from_flow_fields(&active_fields);
            let other = facet_contribution_from_flow_fields(&fields_with_protocol("17"));
            runtime
                .observe_active_contribution(&active_path, &active)
                .unwrap();
            runtime.observe_rotation(&active_path, &other_path).unwrap();
            runtime
                .observe_active_contribution(&other_path, &other)
                .unwrap();
            runtime
                .observe_rotation(&other_path, &tmp.path().join("next.journal"))
                .unwrap();
            runtime.observe_active_path_created(&active_path).unwrap();
            let inventory = [FileInfo {
                file: journal_sdk_registry::repository::File::from_path(&other_path).unwrap(),
                time_range: journal_sdk_registry::TimeRange::Unknown,
            }];
            let plan = runtime.build_reconcile_plan(&inventory);
            assert!(plan.rebuild_archived);
            let cached = fs::read(&runtime.state_path).unwrap();
            let sidecar = sidecar_path(&active_path, "SRC_ADDR");
            let cached_sidecar = fs::read(&sidecar).unwrap();
            let active_scans =
                BTreeMap::from([(active_path.to_str().unwrap().to_string(), active)]);
            let outcome = runtime
                .apply_reconcile_plan(plan, BTreeMap::new(), active_scans.clone())
                .unwrap();
            if other_exists {
                assert_eq!(
                    outcome,
                    FacetReconcileOutcome::Rejected(FacetReconcileRejection::ArchivedScanMissing {
                        path: other_path.to_str().unwrap().to_string(),
                    })
                );
                assert_eq!(
                    runtime.snapshot().fields["PROTOCOL"].values,
                    vec!["6", "17"]
                );
                assert_eq!(fs::read(&runtime.state_path).unwrap(), cached);
                assert_eq!(fs::read(&sidecar).unwrap(), cached_sidecar);
                assert!(
                    runtime
                        .state
                        .lock()
                        .unwrap()
                        .indexed_archived_paths
                        .contains(other_path.to_str().unwrap())
                );
                let plan = runtime.build_reconcile_plan(&inventory);
                assert_eq!(
                    runtime
                        .apply_reconcile_plan(
                            plan,
                            BTreeMap::from([(other_path.to_str().unwrap().to_string(), other)]),
                            active_scans,
                        )
                        .unwrap(),
                    FacetReconcileOutcome::Applied,
                );
                assert_eq!(
                    runtime.snapshot().fields["PROTOCOL"].values,
                    vec!["6", "17"]
                );
            } else {
                assert_eq!(outcome, FacetReconcileOutcome::Applied);
                assert_eq!(runtime.snapshot().fields["PROTOCOL"].values, vec!["6"]);
            }
        }
    }

    #[test]
    fn reconcile_preserves_lifecycle_active_path_during_registry_skew() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join("flows-created-before-plan.journal");
        fs::File::create(&active_path).expect("create active journal placeholder");
        runtime
            .observe_active_path_created(&active_path)
            .expect("observe active path before stale registry plan");
        let stale_plan = runtime.build_reconcile_plan(&[]);
        let live = facet_contribution_from_flow_fields(&fields_with_protocol("17"));

        runtime
            .observe_active_contribution(&active_path, &live)
            .expect("observe first live contribution during scan");
        assert_eq!(
            runtime
                .apply_reconcile_plan(stale_plan, BTreeMap::new(), BTreeMap::new())
                .expect("apply registry-skewed reconcile plan"),
            FacetReconcileOutcome::Applied
        );

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .values,
            vec!["17".to_string()],
            "a registry snapshot older than lifecycle state must not remove the active path"
        );
    }

    #[test]
    fn reconcile_plan_uses_lifecycle_state_for_non_strict_active_filename() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join(
            "system@22222222222222222222222222222222-\
             0000000000000001-00000000000f4240.journal",
        );
        runtime
            .observe_active_path_created(&active_path)
            .expect("observe writer active path");
        let file_info = FileInfo {
            file: journal_sdk_registry::repository::File::from_path(&active_path)
                .expect("parse non-strict writer path"),
            time_range: TimeRange::Unknown,
        };
        assert!(file_info.file.is_archived(), "filename parser control");

        let plan = runtime.build_reconcile_plan(&[file_info]);
        let active_path = active_path.to_string_lossy().to_string();
        assert!(plan.current_active_paths.contains(&active_path));
        assert!(!plan.current_archived_paths.contains(&active_path));
        assert_eq!(plan.active_files_to_scan.len(), 1);
        assert!(plan.archived_files_to_scan.is_empty());
    }

    #[test]
    fn stale_reconcile_does_not_clear_a_newer_archived_rebuild() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-archived.journal");
        let active_path = tmp.path().join("flows-active.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("17"));

        runtime
            .observe_active_contribution(&archived_path, &contribution)
            .expect("observe active contribution");
        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("promote archived contribution");
        let stale_plan = runtime.build_reconcile_plan(&[]);

        runtime
            .observe_deleted_paths(std::slice::from_ref(&archived_path))
            .expect("delete archived path during reconcile scan");
        assert!(matches!(
            runtime
                .apply_reconcile_plan(stale_plan, BTreeMap::new(), BTreeMap::new())
                .expect("reject stale reconcile plan"),
            FacetReconcileOutcome::Rejected(FacetReconcileRejection::TopologyChanged { .. })
        ));

        let state = runtime.state.lock().expect("lock facet state");
        assert!(
            state.rebuild_archived,
            "a stale scan must not clear a newer rebuild request"
        );
        drop(state);
        assert!(
            load_persisted_state(&runtime.state_path)
                .expect("load last clean state")
                .indexed_archived_paths
                .contains(archived_path.to_str().expect("UTF-8 test path")),
            "a stale scan must not replace the last clean state on disk"
        );
    }

    #[test]
    fn runtime_persists_and_reloads_compact_field_stores() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let mut fields = fields_with_protocol("6");
        fields.insert("SRC_ADDR", "192.0.2.10".to_string());
        fields.insert("SRC_AS_NAME", "AS15169 GOOGLE".to_string());
        let contribution = facet_contribution_from_flow_fields(&fields);

        runtime
            .observe_active_contribution(Path::new("/tmp/flows-a.journal"), &contribution)
            .expect("observe active contribution");
        runtime.persist_if_dirty().expect("persist runtime");

        let reloaded = FacetRuntime::new(tmp.path());
        let snapshot = reloaded.snapshot();

        assert_eq!(
            snapshot
                .fields
                .get("PROTOCOL")
                .expect("protocol")
                .total_values,
            1
        );
        assert_eq!(
            snapshot
                .fields
                .get("SRC_ADDR")
                .expect("src addr")
                .total_values,
            1
        );
        assert_eq!(
            snapshot
                .fields
                .get("SRC_AS_NAME")
                .expect("src as")
                .total_values,
            1
        );
    }

    #[test]
    fn runtime_cardinality_snapshot_counts_published_proxy_state() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = Path::new("/tmp/flows-cardinality.journal");

        runtime
            .observe_active_contribution(
                active_path,
                &facet_contribution_from_flow_fields(&fields_with_protocol("6")),
            )
            .expect("observe protocol contribution");

        for asn in 0..=FACET_STATIC_VALUE_LIMIT {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} Provider-{asn:03}"));
            runtime
                .observe_active_contribution(
                    active_path,
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe as-name contribution");
        }

        assert_eq!(
            runtime.cardinality_snapshot(),
            FacetCardinalitySnapshot {
                populated_fields: 2,
                total_values: (FACET_STATIC_VALUE_LIMIT as u64) + 2,
                exposed_values: 1,
                autocomplete_fields: 1,
            }
        );
    }

    #[test]
    fn archive_only_published_rebuild_uses_archived_values_and_autocomplete_threshold() {
        let mut archived_fields = empty_field_stores();

        for asn in 0..=FACET_STATIC_VALUE_LIMIT {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} Provider-{asn:03}"));
            merge_global_contribution(
                &mut archived_fields,
                &facet_contribution_from_flow_fields(&fields),
            );
        }

        let snapshot = published_snapshot_from_archived_and_active_contributions(
            &archived_fields,
            &BTreeMap::new(),
        );
        let src_as_name = snapshot
            .fields
            .get("SRC_AS_NAME")
            .expect("src as name field");

        assert_eq!(src_as_name.total_values, FACET_STATIC_VALUE_LIMIT + 1);
        assert!(
            src_as_name.autocomplete,
            "archive-only rebuild must preserve autocomplete promotion"
        );
        assert!(
            src_as_name.values.is_empty(),
            "autocomplete-promoted archive-only fields must not publish inline values"
        );
    }

    #[test]
    fn persisted_state_rebuilds_derived_presentation_metadata() {
        const ARCHIVED_VALUES: usize = 100;
        let retained_values = (0..ARCHIVED_VALUES)
            .map(|asn| format!("AS{asn:05} Provider-{asn:03}"))
            .collect::<Vec<_>>();
        let mut state = FacetState::from_persisted(PersistedFacetState {
            version: FACET_STATE_VERSION,
            indexed_archived_paths: BTreeSet::new(),
            archived_fields: BTreeMap::from([(
                "SRC_AS_NAME".to_string(),
                PersistedFacetStore::Text(retained_values),
            )]),
            published: BTreeMap::from([(
                "SRC_AS_NAME".to_string(),
                FacetPublishedField {
                    total_values: FACET_STATIC_VALUE_LIMIT,
                    autocomplete: true,
                    values: Vec::new(),
                },
            )]),
        });

        let src_as_name = state
            .published
            .fields
            .get("SRC_AS_NAME")
            .expect("src as name field");
        assert_eq!(src_as_name.total_values, ARCHIVED_VALUES);
        assert!(!src_as_name.autocomplete);
        assert_eq!(src_as_name.values.len(), ARCHIVED_VALUES);

        let mut active_contribution = FacetFileContribution::default();
        for asn in ARCHIVED_VALUES..FACET_STATIC_VALUE_LIMIT {
            active_contribution
                .insert_text_static("SRC_AS_NAME", &format!("AS{asn:05} Provider-{asn:03}"));
        }
        state.active_contributions.insert(
            "/tmp/flows-threshold-active.journal".to_string(),
            active_contribution,
        );
        rebuild_published_fields(&mut state);

        let rebuilt = state
            .published
            .fields
            .get("SRC_AS_NAME")
            .expect("rebuilt src as name field");
        assert_eq!(rebuilt.total_values, FACET_STATIC_VALUE_LIMIT);
        assert!(!rebuilt.autocomplete);
        assert_eq!(rebuilt.values.len(), FACET_STATIC_VALUE_LIMIT);
    }

    #[test]
    fn published_snapshot_promotes_and_demotes_with_retained_cardinality() {
        let mut promoted_contribution = FacetFileContribution::default();
        for asn in 0..=FACET_STATIC_VALUE_LIMIT {
            promoted_contribution
                .insert_text_static("SRC_AS_NAME", &format!("AS{asn:05} Provider-{asn:03}"));
        }
        let mut active_contributions = BTreeMap::from([(
            "/tmp/flows-threshold.journal".to_string(),
            promoted_contribution,
        )]);

        let promoted = published_snapshot_from_archived_and_active_contributions(
            &empty_field_stores(),
            &active_contributions,
        );
        let promoted_field = promoted
            .fields
            .get("SRC_AS_NAME")
            .expect("promoted src as name");
        assert_eq!(promoted_field.total_values, FACET_STATIC_VALUE_LIMIT + 1);
        assert!(promoted_field.autocomplete);
        assert!(promoted_field.values.is_empty());

        let mut demoted_contribution = FacetFileContribution::default();
        for asn in 0..FACET_STATIC_VALUE_LIMIT {
            demoted_contribution
                .insert_text_static("SRC_AS_NAME", &format!("AS{asn:05} Provider-{asn:03}"));
        }
        active_contributions.insert(
            "/tmp/flows-threshold.journal".to_string(),
            demoted_contribution,
        );

        let demoted = published_snapshot_from_archived_and_active_contributions(
            &empty_field_stores(),
            &active_contributions,
        );
        let demoted_field = demoted
            .fields
            .get("SRC_AS_NAME")
            .expect("demoted src as name");
        assert_eq!(demoted_field.total_values, FACET_STATIC_VALUE_LIMIT);
        assert!(!demoted_field.autocomplete);
        assert_eq!(demoted_field.values.len(), FACET_STATIC_VALUE_LIMIT);
    }

    #[test]
    fn runtime_skips_persistence_when_active_contribution_is_unchanged() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join("flows-unchanged-contribution.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_contribution(&active_path, &contribution)
            .expect("observe active contribution");
        runtime.persist_if_dirty().expect("persist initial state");

        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let writes = Arc::new(AtomicUsize::new(0));
        let writes_for_hook = Arc::clone(&writes);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if path == state_path {
                writes_for_hook.fetch_add(1, Ordering::Relaxed);
            }
        }));

        runtime
            .observe_active_contribution(&active_path, &contribution)
            .expect("observe duplicate active contribution");
        runtime.persist_if_dirty().expect("persist unchanged state");

        assert_eq!(
            writes.load(Ordering::Relaxed),
            0,
            "unchanged active contributions must not rewrite facet state"
        );
    }

    #[test]
    fn runtime_skips_persistence_when_active_record_is_unchanged() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join("flows-unchanged-record.journal");
        let record = FlowRecord::from_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_record(&active_path, &record)
            .expect("observe active record");
        runtime.persist_if_dirty().expect("persist initial state");

        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let writes = Arc::new(AtomicUsize::new(0));
        let writes_for_hook = Arc::clone(&writes);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if path == state_path {
                writes_for_hook.fetch_add(1, Ordering::Relaxed);
            }
        }));

        runtime
            .observe_active_record(&active_path, &record)
            .expect("observe duplicate active record");
        runtime.persist_if_dirty().expect("persist unchanged state");

        assert_eq!(
            writes.load(Ordering::Relaxed),
            0,
            "unchanged active records must not rewrite facet state"
        );
    }

    #[test]
    fn runtime_persists_and_reloads_new_active_contribution_value() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = tmp.path().join("flows-changed-contribution.journal");
        let first = facet_contribution_from_flow_fields(&fields_with_protocol("6"));
        let second = facet_contribution_from_flow_fields(&fields_with_protocol("17"));

        runtime
            .observe_active_contribution(&active_path, &first)
            .expect("observe first active contribution");
        runtime.persist_if_dirty().expect("persist initial state");

        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let writes = Arc::new(AtomicUsize::new(0));
        let writes_for_hook = Arc::clone(&writes);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if path == state_path {
                writes_for_hook.fetch_add(1, Ordering::Relaxed);
            }
        }));

        runtime
            .observe_active_contribution(&active_path, &second)
            .expect("observe changed active contribution");
        runtime.persist_if_dirty().expect("persist changed state");

        assert_eq!(
            writes.load(Ordering::Relaxed),
            1,
            "new active contribution values must persist once"
        );
        assert_eq!(
            FacetRuntime::new(tmp.path())
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .total_values,
            2
        );
    }

    #[test]
    fn runtime_active_duplicate_of_archived_value_does_not_republish_or_persist() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-archived-duplicate.journal");
        let active_path = tmp.path().join("flows-active-duplicate.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_contribution(&archived_path, &contribution)
            .expect("observe archived contribution");
        runtime
            .observe_rotation(
                &archived_path,
                &tmp.path().join("flows-archived-duplicate-next.journal"),
            )
            .expect("promote contribution to archived state");

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .total_values,
            1
        );

        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let writes = Arc::new(AtomicUsize::new(0));
        let writes_for_hook = Arc::clone(&writes);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if path == state_path {
                writes_for_hook.fetch_add(1, Ordering::Relaxed);
            }
        }));

        runtime
            .observe_active_contribution(&active_path, &contribution)
            .expect("observe archived duplicate on active path");
        runtime
            .persist_if_dirty()
            .expect("persist duplicate active state");

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .total_values,
            1,
            "active duplicates of archived values must not inflate published facets"
        );
        assert_eq!(
            writes.load(Ordering::Relaxed),
            0,
            "active duplicates of archived values must not rewrite facet state"
        );
    }

    #[test]
    fn runtime_active_duplicate_across_active_paths_counts_once() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_a = tmp.path().join("flows-active-a.journal");
        let active_b = tmp.path().join("flows-active-b.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_contribution(&active_a, &contribution)
            .expect("observe first active contribution");
        runtime
            .persist_if_dirty()
            .expect("persist first active state");

        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let writes = Arc::new(AtomicUsize::new(0));
        let writes_for_hook = Arc::clone(&writes);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if path == state_path {
                writes_for_hook.fetch_add(1, Ordering::Relaxed);
            }
        }));

        runtime
            .observe_active_contribution(&active_b, &contribution)
            .expect("observe duplicate active contribution");
        runtime
            .persist_if_dirty()
            .expect("persist duplicate active state");

        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .total_values,
            1,
            "duplicate active values across files must publish once"
        );
        assert_eq!(
            writes.load(Ordering::Relaxed),
            0,
            "duplicate active values across files must not rewrite facet state"
        );

        let state = runtime.state.lock().expect("lock facet state");
        assert_eq!(
            state.active_contributions.len(),
            2,
            "duplicate active files must still be retained for later rotation"
        );
    }

    #[test]
    fn runtime_persistence_skips_stale_snapshots() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let stale_path = String::from("/tmp/flows-stale.journal");
        let fresh_path = String::from("/tmp/flows-fresh.journal");

        let stale_snapshot = {
            let mut state = runtime.state.lock().expect("lock facet state");
            let stale = facet_contribution_from_flow_fields(&fields_with_protocol("6"));
            merge_global_contribution(&mut state.archived_fields, &stale);
            state.indexed_archived_paths.insert(stale_path.clone());
            rebuild_published_fields(&mut state);
            mark_dirty(&mut state);
            runtime
                .prepare_persist_snapshot_locked(&mut state)
                .expect("prepare stale snapshot")
                .expect("stale snapshot")
        };

        let fresh_snapshot = {
            let mut state = runtime.state.lock().expect("lock facet state");
            let fresh = facet_contribution_from_flow_fields(&fields_with_protocol("17"));
            merge_global_contribution(&mut state.archived_fields, &fresh);
            state.indexed_archived_paths.insert(fresh_path.clone());
            rebuild_published_fields(&mut state);
            mark_dirty(&mut state);
            runtime
                .prepare_persist_snapshot_locked(&mut state)
                .expect("prepare fresh snapshot")
                .expect("fresh snapshot")
        };

        runtime
            .persist_snapshot(Some(fresh_snapshot))
            .expect("persist fresh snapshot");
        runtime
            .persist_snapshot(Some(stale_snapshot))
            .expect("skip stale snapshot");

        let persisted = load_persisted_state(&runtime.state_path).expect("load persisted state");
        assert!(persisted.indexed_archived_paths.contains(&stale_path));
        assert!(
            persisted.indexed_archived_paths.contains(&fresh_path),
            "older persistence snapshots must not overwrite newer state"
        );
    }

    #[test]
    fn pending_archived_rebuild_is_not_persisted_as_clean_state() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("deleted-before-rebuild.journal");
        let active_path = tmp.path().join("next-active.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("17"));

        runtime
            .observe_active_contribution(&archived_path, &contribution)
            .expect("observe active contribution");
        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("persist archived contribution");
        assert!(
            load_persisted_state(&runtime.state_path)
                .expect("load pre-deletion state")
                .indexed_archived_paths
                .contains(archived_path.to_str().expect("UTF-8 test path"))
        );

        runtime
            .observe_deleted_paths(std::slice::from_ref(&archived_path))
            .expect("mark archived path deleted");
        let disk_state = load_persisted_state(&runtime.state_path)
            .expect("previous clean state must remain on disk");
        assert!(
            disk_state
                .indexed_archived_paths
                .contains(archived_path.to_str().expect("UTF-8 test path")),
            "an intermediate store containing deleted values must not replace the last clean state"
        );

        let restarted = FacetRuntime::new(tmp.path());
        assert!(
            restarted.build_reconcile_plan(&[]).rebuild_archived,
            "the previous state must force a rebuild after restart"
        );
    }

    #[test]
    fn runtime_reconcile_persists_cleared_active_contributions() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = String::from("/tmp/flows-active.journal");
        let contribution = facet_contribution_from_flow_fields(&fields_with_protocol("6"));

        runtime
            .observe_active_contribution(Path::new(&active_path), &contribution)
            .expect("observe active contribution");
        runtime.persist_if_dirty().expect("persist active state");
        assert!(
            FacetRuntime::new(tmp.path())
                .snapshot()
                .fields
                .contains_key("PROTOCOL"),
            "setup should persist the active published facet"
        );

        let topology_generation = runtime
            .state
            .lock()
            .expect("lock facet state")
            .topology_generation;
        runtime
            .apply_reconcile_plan(
                FacetReconcilePlan {
                    topology_generation,
                    current_archived_paths: BTreeSet::new(),
                    current_active_paths: BTreeSet::new(),
                    archived_files_to_scan: Vec::new(),
                    active_files_to_scan: Vec::new(),
                    rebuild_archived: false,
                },
                BTreeMap::new(),
                BTreeMap::new(),
            )
            .expect("reconcile empty active state");

        assert!(
            FacetRuntime::new(tmp.path())
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("protocol field")
                .total_values
                == 0,
            "cleared active facets must not reload from stale persisted state"
        );
    }

    #[test]
    fn runtime_autocomplete_reads_promoted_archived_sidecar_values() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-promoted.journal");
        let active_path = tmp.path().join("flows-promoted-next.journal");

        for value in 0..=FACET_STATIC_VALUE_LIMIT {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{value:03} EXAMPLE"));
            let contribution = facet_contribution_from_flow_fields(&fields);
            runtime
                .observe_active_contribution(&archived_path, &contribution)
                .expect("observe contribution");
        }

        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate file");

        let results = runtime
            .autocomplete("SRC_AS_NAME", "AS11")
            .expect("autocomplete values");

        assert!(
            results.iter().any(|value| value == "AS110 EXAMPLE"),
            "expected promoted sidecar autocomplete to return archived values"
        );
    }

    #[test]
    fn runtime_persists_full_width_fragment_id_to_state_and_sidecar() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-fragment-id.journal");
        let active_path = tmp.path().join("flows-fragment-id-next.journal");
        let record = FlowRecord {
            ip_fragment_id: 70_000,
            ..FlowRecord::default()
        };

        runtime
            .observe_active_record(&archived_path, &record)
            .expect("observe fragment ID");
        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate fragment ID journal");

        let sidecar = sidecar_path(&archived_path, "IP_FRAGMENT_ID");
        assert!(sidecar.exists(), "fragment ID sidecar must be written");
        assert_eq!(
            search_sidecar(
                &archived_path,
                "IP_FRAGMENT_ID",
                "70000",
                10,
                AutocompleteMatchKind::Prefix,
            )
            .expect("search fragment ID sidecar"),
            vec!["70000".to_string()]
        );

        let reloaded = FacetRuntime::new(tmp.path());
        let field = reloaded
            .snapshot()
            .fields
            .get("IP_FRAGMENT_ID")
            .cloned()
            .expect("reloaded fragment ID field");
        assert_eq!(field.total_values, 1);
        assert_eq!(field.values, vec!["70000".to_string()]);
    }

    #[test]
    fn runtime_preserves_zero_protocol_from_active_record_through_rotation() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-protocol-zero.journal");
        let active_path = tmp.path().join("flows-protocol-zero-next.journal");
        let record = FlowRecord {
            protocol: 0,
            ..FlowRecord::default()
        };

        runtime
            .observe_active_record(&archived_path, &record)
            .expect("observe protocol zero");
        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("active protocol field")
                .values,
            vec!["0".to_string()]
        );

        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate protocol-zero journal");

        let reloaded = FacetRuntime::new(tmp.path());
        assert_eq!(
            reloaded
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("archived protocol field")
                .values,
            vec!["0".to_string()]
        );
    }

    #[test]
    fn runtime_rebuilds_legacy_fragment_facets_once() {
        const LEGACY_FACET_STATE_VERSION: u32 = 5;

        assert_eq!(LEGACY_FACET_STATE_VERSION, 5);
        assert!(LEGACY_FACET_STATE_VERSION < FACET_STATE_VERSION);

        let tmp = tempfile::tempdir().expect("create temp dir");
        let file_info = write_archived_fragment_journal(tmp.path(), &[42, 70_000]);
        let archived_journal =
            JournalFile::<Mmap>::open(&file_info.file, FACET_CACHE_JOURNAL_WINDOW_SIZE)
                .expect("open archived fragment journal");
        assert_eq!(
            archived_journal.journal_header_ref().state,
            JournalState::Archived as u8,
            "the upgrade fixture must exercise a genuinely archived journal"
        );
        drop(archived_journal);
        let archived_path = file_info.file.path().to_string();
        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let legacy_state = PersistedFacetState {
            version: LEGACY_FACET_STATE_VERSION,
            indexed_archived_paths: BTreeSet::from([archived_path.clone()]),
            archived_fields: BTreeMap::from([
                (
                    "IP_FRAGMENT_ID".to_string(),
                    PersistedFacetStore::DenseU16(vec![42]),
                ),
                (
                    "PROTOCOL".to_string(),
                    PersistedFacetStore::DenseU8(vec![17]),
                ),
            ]),
            published: BTreeMap::from([
                (
                    "IP_FRAGMENT_ID".to_string(),
                    FacetPublishedField {
                        total_values: 1,
                        autocomplete: false,
                        values: vec!["42".to_string()],
                    },
                ),
                (
                    "PROTOCOL".to_string(),
                    FacetPublishedField {
                        total_values: 1,
                        autocomplete: false,
                        values: vec!["17".to_string()],
                    },
                ),
            ]),
        };
        persist_state_snapshot(
            &state_path,
            &encode_persisted_facet_state(&legacy_state).expect("encode legacy facet state"),
        )
        .expect("persist legacy facet state");

        let first_start = FacetRuntime::new(tmp.path());
        assert!(
            !first_start.is_ready(),
            "legacy state must not mark the corrected catalog ready"
        );
        let first_plan = first_start.build_reconcile_plan(std::slice::from_ref(&file_info));
        assert_eq!(
            first_plan.archived_files_to_scan.len(),
            1,
            "the retained journal marked indexed by v5 must be rescanned"
        );
        let contribution = scan_registry_file_contribution(&first_plan.archived_files_to_scan[0])
            .expect("rescan retained fragment journal");
        first_start
            .apply_reconcile_plan(
                first_plan,
                BTreeMap::from([(archived_path.clone(), contribution)]),
                BTreeMap::new(),
            )
            .expect("apply corrected facet rebuild");

        let rebuilt = first_start.snapshot();
        let fragment_ids = rebuilt
            .fields
            .get("IP_FRAGMENT_ID")
            .expect("rebuilt fragment ID field");
        assert_eq!(fragment_ids.total_values, 2);
        assert_eq!(
            fragment_ids.values,
            vec!["42".to_string(), "70000".to_string()]
        );
        assert_eq!(
            rebuilt
                .fields
                .get("PROTOCOL")
                .expect("rebuilt protocol field")
                .values,
            vec!["17".to_string()],
            "unaffected facets must be reconstructed from the same retained journal"
        );
        assert_eq!(
            search_sidecar(
                Path::new(&archived_path),
                "IP_FRAGMENT_ID",
                "",
                10,
                AutocompleteMatchKind::Prefix,
            )
            .expect("search rebuilt fragment sidecar"),
            vec!["42".to_string(), "70000".to_string()]
        );

        let persisted = load_persisted_state(&state_path).expect("load rebuilt facet state");
        assert_eq!(persisted.version, FACET_STATE_VERSION);
        assert!(persisted.indexed_archived_paths.contains(&archived_path));
        drop(first_start);

        let second_start = FacetRuntime::new(tmp.path());
        assert!(second_start.is_ready());
        let second_plan = second_start.build_reconcile_plan(&[file_info]);
        assert!(
            second_plan.archived_files_to_scan.is_empty(),
            "the upgraded state must not rescan the retained journal again"
        );
        assert!(second_plan.active_files_to_scan.is_empty());
        assert!(!second_plan.rebuild_archived);
        assert_eq!(
            second_start
                .snapshot()
                .fields
                .get("IP_FRAGMENT_ID")
                .expect("reloaded fragment ID field")
                .values,
            vec!["42".to_string(), "70000".to_string()]
        );
    }

    #[test]
    fn runtime_migrates_only_v6_direction_from_a_real_archived_journal() {
        const NUMERIC_DIRECTION_STATE_VERSION: u32 = 6;

        assert_eq!(
            FACET_STATE_VERSION,
            NUMERIC_DIRECTION_STATE_VERSION + 1,
            "direction's facet-kind change requires one state-version bump"
        );

        let tmp = tempfile::tempdir().expect("create temp dir");
        let file_info = write_archived_direction_journal(
            tmp.path(),
            &[FlowDirection::Ingress, FlowDirection::Egress],
        );
        let archived_path = file_info.file.path().to_string();
        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let old_state = PersistedFacetState {
            version: NUMERIC_DIRECTION_STATE_VERSION,
            indexed_archived_paths: BTreeSet::from([archived_path.clone()]),
            archived_fields: BTreeMap::from([
                (
                    "DIRECTION".to_string(),
                    PersistedFacetStore::DenseU8(vec![0]),
                ),
                (
                    "PROTOCOL".to_string(),
                    PersistedFacetStore::DenseU8(vec![17]),
                ),
            ]),
            published: BTreeMap::from([
                (
                    "DIRECTION".to_string(),
                    FacetPublishedField {
                        total_values: 1,
                        autocomplete: false,
                        values: vec!["0".to_string()],
                    },
                ),
                (
                    "PROTOCOL".to_string(),
                    FacetPublishedField {
                        total_values: 1,
                        autocomplete: false,
                        values: vec!["17".to_string()],
                    },
                ),
            ]),
        };
        persist_state_snapshot(
            &state_path,
            &encode_persisted_facet_state(&old_state).expect("encode v6 facet state"),
        )
        .expect("persist v6 facet state");

        let runtime = FacetRuntime::new(tmp.path());
        assert!(
            runtime.is_ready(),
            "compatible v6 state must remain queryable during migration"
        );
        assert!(runtime.direction_migration_pending());
        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("DIRECTION")
                .expect("direction field")
                .total_values,
            0
        );
        assert_eq!(
            runtime
                .snapshot()
                .fields
                .get("PROTOCOL")
                .expect("preserved protocol field")
                .values,
            vec!["17".to_string()]
        );
        let plan = runtime.build_reconcile_plan(std::slice::from_ref(&file_info));
        assert!(
            plan.archived_files_to_scan.is_empty(),
            "the compatible archived fields must not be rebuilt at startup"
        );

        let mut active_fields = FlowFields::new();
        active_fields.insert("DIRECTION", "egress".to_string());
        active_fields.insert("PROTOCOL", "6".to_string());
        active_fields.insert("SRC_AS_NAME", "AS64512 EXAMPLE".to_string());
        runtime
            .observe_active_contribution(
                Path::new("/tmp/active-during-direction-migration.journal"),
                &facet_contribution_from_flow_fields(&active_fields),
            )
            .expect("observe live contribution during migration");
        runtime
            .persist_if_dirty()
            .expect("skip persistence while migration is pending");
        assert_eq!(
            load_persisted_state(&state_path)
                .expect("reload original v6 state")
                .version,
            NUMERIC_DIRECTION_STATE_VERSION,
            "v7 must not be persisted before the archived scan succeeds"
        );

        let direction_scan =
            scan_registry_file_contribution_for_fields(&file_info, &["DIRECTION".to_string()])
                .expect("scan archived DIRECTION through the production reader");
        assert!(
            runtime
                .complete_direction_migration(
                    &BTreeSet::from([archived_path.clone()]),
                    BTreeMap::from([(archived_path.clone(), direction_scan)]),
                )
                .expect("apply DIRECTION migration")
        );

        let migrated = runtime.snapshot();
        assert_eq!(
            migrated
                .fields
                .get("DIRECTION")
                .expect("migrated direction")
                .values,
            vec!["egress".to_string(), "ingress".to_string()]
        );
        assert_eq!(
            migrated
                .fields
                .get("PROTOCOL")
                .expect("compatible and live protocols")
                .values,
            vec!["6".to_string(), "17".to_string()]
        );
        assert_eq!(
            migrated
                .fields
                .get("SRC_AS_NAME")
                .expect("live field")
                .values,
            vec!["AS64512 EXAMPLE".to_string()],
            "targeted migration must preserve live contributions"
        );
        let persisted = load_persisted_state(&state_path).expect("load migrated v7 state");
        assert_eq!(persisted.version, FACET_STATE_VERSION);
        assert!(matches!(
            persisted.archived_fields.get("PROTOCOL"),
            Some(PersistedFacetStore::DenseU8(values)) if values == &[17]
        ));

        let restarted = FacetRuntime::new(tmp.path());
        assert!(restarted.is_ready());
        assert!(!restarted.direction_migration_pending());
        assert!(
            restarted
                .build_reconcile_plan(&[file_info])
                .archived_files_to_scan
                .is_empty(),
            "v7 restart must not scan the retained journal again"
        );
    }

    #[test]
    fn direction_migration_retries_when_archived_paths_change() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let original_path = "/tmp/original-direction.journal".to_string();
        let old_state = PersistedFacetState {
            version: DIRECTION_MIGRATION_SOURCE_VERSION,
            indexed_archived_paths: BTreeSet::from([original_path.clone()]),
            archived_fields: BTreeMap::from([(
                "PROTOCOL".to_string(),
                PersistedFacetStore::DenseU8(vec![17]),
            )]),
            published: BTreeMap::new(),
        };
        persist_state_snapshot(
            &state_path,
            &encode_persisted_facet_state(&old_state).expect("encode v6 facet state"),
        )
        .expect("persist v6 facet state");
        let runtime = FacetRuntime::new(tmp.path());
        let original_scan = facet_contribution_from_flow_fields(&FlowFields::from([(
            "DIRECTION",
            "ingress".to_string(),
        )]));

        let rotated_path = Path::new("/tmp/rotated-direction.journal");
        runtime
            .observe_active_contribution(
                rotated_path,
                &facet_contribution_from_flow_fields(&FlowFields::from([(
                    "DIRECTION",
                    "egress".to_string(),
                )])),
            )
            .expect("observe concurrent active journal");
        runtime
            .observe_rotation(rotated_path, Path::new("/tmp/next-direction.journal"))
            .expect("rotate journal during migration");

        assert!(
            !runtime
                .complete_direction_migration(
                    &BTreeSet::from([original_path.clone()]),
                    BTreeMap::from([(original_path, original_scan)]),
                )
                .expect("reject stale migration scan")
        );
        assert!(runtime.direction_migration_pending());
        assert_eq!(
            load_persisted_state(&state_path)
                .expect("reload original state after retry")
                .version,
            DIRECTION_MIGRATION_SOURCE_VERSION
        );
    }

    #[test]
    fn empty_v6_direction_migration_persists_v7_without_a_journal_scan() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        let old_state = PersistedFacetState {
            version: DIRECTION_MIGRATION_SOURCE_VERSION,
            indexed_archived_paths: BTreeSet::new(),
            archived_fields: BTreeMap::new(),
            published: BTreeMap::new(),
        };
        persist_state_snapshot(
            &state_path,
            &encode_persisted_facet_state(&old_state).expect("encode empty v6 facet state"),
        )
        .expect("persist empty v6 facet state");
        let runtime = FacetRuntime::new(tmp.path());

        assert!(
            runtime
                .complete_direction_migration(&BTreeSet::new(), BTreeMap::new())
                .expect("complete empty DIRECTION migration")
        );
        assert!(!runtime.direction_migration_pending());
        assert_eq!(
            load_persisted_state(&state_path)
                .expect("load empty migrated state")
                .version,
            FACET_STATE_VERSION
        );
    }

    #[test]
    fn runtime_rotation_does_not_hold_state_lock_during_disk_writes() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = Arc::new(FacetRuntime::new(tmp.path()));
        let archived_path = tmp.path().join("flows-lock-scope.journal");
        let active_path = tmp.path().join("flows-lock-scope-next.journal");

        let mut fields = FlowFields::new();
        fields.insert("SRC_AS_NAME", "AS64512 EXAMPLE".to_string());
        let contribution = facet_contribution_from_flow_fields(&fields);
        runtime
            .observe_active_contribution(&archived_path, &contribution)
            .expect("observe active contribution");

        let hook_calls = Arc::new(AtomicUsize::new(0));
        let hook_base = tmp.path().to_path_buf();
        let hook_runtime = Arc::clone(&runtime);
        let hook_counter = Arc::clone(&hook_calls);
        let _hook_guard = install_facet_disk_write_hook(Arc::new(move |path| {
            if !path.starts_with(&hook_base) {
                return;
            }
            let guard = hook_runtime
                .state
                .try_lock()
                .expect("facet state lock must be free before disk writes");
            drop(guard);
            hook_counter.fetch_add(1, Ordering::Relaxed);
        }));

        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate file");

        assert!(
            hook_calls.load(Ordering::Relaxed) >= 2,
            "rotation should perform sidecar and state writes through the hook"
        );
    }

    #[test]
    fn read_only_runtime_does_not_write_state_or_sidecars() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new_read_only(tmp.path());
        let archived_path = tmp.path().join("flows-promoted.journal");

        for value in 0..=FACET_STATIC_VALUE_LIMIT {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{value:03} EXAMPLE"));
            let contribution = facet_contribution_from_flow_fields(&fields);
            runtime
                .observe_active_contribution(&archived_path, &contribution)
                .expect("observe contribution");
        }

        runtime
            .observe_rotation(
                &archived_path,
                &tmp.path().join("flows-promoted-next.journal"),
            )
            .expect("rotate file");

        assert!(
            !tmp.path().join(FACET_STATE_FILE_NAME).exists(),
            "read-only facet runtime must not write facet state"
        );
        assert!(
            !super::sidecar::sidecar_path(&archived_path, "SRC_AS_NAME").exists(),
            "read-only facet runtime must not write sidecars"
        );

        let results = runtime
            .autocomplete("SRC_AS_NAME", "AS11")
            .expect("autocomplete values");

        assert!(
            results.iter().any(|value| value == "AS110 EXAMPLE"),
            "read-only mode should search promoted archived values from memory"
        );
    }

    #[test]
    fn read_only_runtime_reads_existing_sidecar_files() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let archived_path = tmp.path().join("flows-promoted.journal");
        let runtime = FacetRuntime::new(tmp.path());

        for value in 0..=FACET_STATIC_VALUE_LIMIT {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{value:03} EXAMPLE"));
            let contribution = facet_contribution_from_flow_fields(&fields);
            runtime
                .observe_active_contribution(&archived_path, &contribution)
                .expect("observe contribution");
        }

        runtime
            .observe_rotation(
                &archived_path,
                &tmp.path().join("flows-promoted-next.journal"),
            )
            .expect("rotate file");

        let runtime = FacetRuntime::new_read_only(tmp.path());
        {
            let mut state = runtime.state.lock().expect("lock facet state");
            state.archived_fields.clear();
        }

        let results = runtime
            .autocomplete("SRC_AS_NAME", "AS11")
            .expect("autocomplete values");

        assert!(
            results.iter().any(|value| value == "AS110 EXAMPLE"),
            "read-only mode should search existing sidecar files"
        );
    }

    #[test]
    fn runtime_autocomplete_text_field_uses_substring_matching() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());

        let mut fields = FlowFields::new();
        fields.insert("SRC_AS_NAME", "AS20940 Akamai International".to_string());
        runtime
            .observe_active_contribution(
                Path::new("/tmp/flows-substring-active.journal"),
                &facet_contribution_from_flow_fields(&fields),
            )
            .expect("observe substring contribution");

        let mid_token = runtime
            .autocomplete("SRC_AS_NAME", "Akamai")
            .expect("autocomplete by org name");
        assert!(
            mid_token
                .iter()
                .any(|v| v == "AS20940 Akamai International"),
            "substring search on AS_NAME must match the organisation token; got {mid_token:?}"
        );

        let inner_token = runtime
            .autocomplete("SRC_AS_NAME", "kamai")
            .expect("autocomplete by inner substring");
        assert!(
            inner_token
                .iter()
                .any(|v| v == "AS20940 Akamai International"),
            "substring search must match a non-prefix substring; got {inner_token:?}"
        );

        let prefix_still_works = runtime
            .autocomplete("SRC_AS_NAME", "AS20940")
            .expect("autocomplete by AS prefix");
        assert!(
            prefix_still_works
                .iter()
                .any(|v| v == "AS20940 Akamai International"),
            "AS-number prefix must still match; got {prefix_still_works:?}"
        );
    }

    #[test]
    fn runtime_autocomplete_text_substring_survives_archive_promotion() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-substring-archived.journal");
        let active_path = tmp.path().join("flows-substring-archived-next.journal");

        for asn in 0..=FACET_STATIC_VALUE_LIMIT as u32 {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} Akamai-{asn:03}"));
            runtime
                .observe_active_contribution(
                    &archived_path,
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe contribution");
        }

        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate file");

        let results = runtime
            .autocomplete("SRC_AS_NAME", "Akamai")
            .expect("autocomplete via promoted sidecar");

        assert!(
            !results.is_empty(),
            "promoted sidecar must return substring matches"
        );
        assert!(
            results.iter().all(|v| v.contains("Akamai")),
            "every result must contain the search term; got {results:?}"
        );
    }

    #[test]
    fn runtime_autocomplete_text_substring_matches_across_multiple_sidecars() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());

        // Two journals, each promoted to sidecar by exceeding the static-value
        // limit of 256 distinct values. Each sidecar has only 30 entries that
        // match the search term, so neither alone can fill
        // FACET_AUTOCOMPLETE_LIMIT (256) and the loop must reach both sidecars.
        let paths = [
            tmp.path().join("flows-multi-a.journal"),
            tmp.path().join("flows-multi-b.journal"),
        ];
        for (idx, journal_path) in paths.iter().enumerate() {
            for asn in 0..=FACET_STATIC_VALUE_LIMIT as u32 {
                let mut fields = FlowFields::new();
                let unique_asn = asn + (idx as u32) * 1000;
                let label = if asn < 30 {
                    format!("AS{unique_asn:05} Provider-{idx}-{asn:03}")
                } else {
                    format!("AS{unique_asn:05} Filler-{idx}-{asn:03}")
                };
                fields.insert("SRC_AS_NAME", label);
                runtime
                    .observe_active_contribution(
                        journal_path,
                        &facet_contribution_from_flow_fields(&fields),
                    )
                    .expect("observe contribution");
            }
            let active_path = tmp.path().join(format!("flows-multi-{idx}-rot.journal"));
            runtime
                .observe_rotation(journal_path, &active_path)
                .expect("rotate file");
        }

        let results = runtime
            .autocomplete("SRC_AS_NAME", "Provider-")
            .expect("autocomplete across sidecars");

        let from_a = results.iter().any(|v| v.contains("Provider-0-"));
        let from_b = results.iter().any(|v| v.contains("Provider-1-"));
        assert!(
            from_a && from_b,
            "expected hits from both sidecars; got {results:?}"
        );
        assert!(
            results.iter().all(|v| v.contains("Provider-")),
            "every result must match the search term; got {results:?}"
        );
    }

    #[test]
    fn runtime_autocomplete_text_empty_term_returns_some_values() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());

        for asn in 0..5u32 {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} EXAMPLE-{asn}"));
            runtime
                .observe_active_contribution(
                    Path::new("/tmp/flows-empty-term.journal"),
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe contribution");
        }

        let results = runtime
            .autocomplete("SRC_AS_NAME", "")
            .expect("autocomplete with empty term");
        assert_eq!(
            results.len(),
            5,
            "empty term must surface every value (limited by FACET_AUTOCOMPLETE_LIMIT); got {results:?}"
        );
    }

    #[test]
    fn runtime_autocomplete_returns_up_to_256_unique_values() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let active_path = Path::new("/tmp/flows-autocomplete-limit.journal");

        for asn in 0..300u32 {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} Provider-{asn:03}"));
            runtime
                .observe_active_contribution(
                    active_path,
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe contribution");
        }

        let results = runtime
            .autocomplete("SRC_AS_NAME", "")
            .expect("autocomplete values");
        let unique = results.iter().collect::<BTreeSet<_>>();

        assert_eq!(FACET_AUTOCOMPLETE_LIMIT, 256);
        assert_eq!(results.len(), FACET_AUTOCOMPLETE_LIMIT);
        assert_eq!(unique.len(), FACET_AUTOCOMPLETE_LIMIT);
    }

    #[test]
    fn runtime_autocomplete_text_long_term_returns_no_match_without_panicking() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());

        let mut fields = FlowFields::new();
        fields.insert("SRC_AS_NAME", "AS20940 Akamai International".to_string());
        runtime
            .observe_active_contribution(
                Path::new("/tmp/flows-long-term.journal"),
                &facet_contribution_from_flow_fields(&fields),
            )
            .expect("observe contribution");

        let term = "x".repeat(200);
        let results = runtime
            .autocomplete("SRC_AS_NAME", &term)
            .expect("autocomplete with long term");
        assert!(results.is_empty(), "got {results:?}");
    }

    #[test]
    fn runtime_autocomplete_promotion_threshold_at_exact_limit() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = Path::new("/tmp/flows-threshold.journal");

        // Promotion fires only after the complete static vocabulary no longer fits.
        for asn in 0..FACET_STATIC_VALUE_LIMIT as u32 {
            let mut fields = FlowFields::new();
            fields.insert("SRC_AS_NAME", format!("AS{asn:05} Provider-{asn:03}"));
            runtime
                .observe_active_contribution(
                    archived_path,
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe contribution");
        }
        runtime
            .observe_rotation(archived_path, Path::new("/tmp/flows-threshold-rot.journal"))
            .expect("rotate file");

        let results = runtime
            .autocomplete("SRC_AS_NAME", "Provider-")
            .expect("autocomplete at threshold");
        assert!(
            !results.is_empty(),
            "exact-threshold archived-in-memory path must still match"
        );
        assert!(
            results.iter().all(|v| v.contains("Provider-")),
            "got {results:?}"
        );
    }

    #[test]
    fn runtime_autocomplete_ip_field_keeps_prefix_matching() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());

        for last in 0..3u32 {
            let mut fields = FlowFields::new();
            fields.insert("SRC_ADDR", format!("10.0.0.{last}"));
            runtime
                .observe_active_contribution(
                    Path::new("/tmp/flows-ip-prefix.journal"),
                    &facet_contribution_from_flow_fields(&fields),
                )
                .expect("observe ip contribution");
        }

        let prefix_hit = runtime
            .autocomplete("SRC_ADDR", "10.0.")
            .expect("autocomplete by ip prefix");
        assert_eq!(prefix_hit.len(), 3, "got {prefix_hit:?}");

        let middle_octet_miss = runtime
            .autocomplete("SRC_ADDR", "0.0.0")
            .expect("autocomplete by middle substring");
        assert!(
            middle_octet_miss.is_empty(),
            "IP autocomplete must remain prefix-only; got {middle_octet_miss:?}"
        );
    }

    #[test]
    fn runtime_retained_ip_network_presence_matches_active_and_archived_values_by_field_and_family()
    {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let archived_path = tmp.path().join("flows-ip-networks.journal");
        let active_path = tmp.path().join("flows-ip-networks-next.journal");

        let mut archived_fields = FlowFields::new();
        archived_fields.insert("SRC_ADDR", "10.42.1.9".to_string());
        archived_fields.insert("DST_ADDR", "2001:db8:1::9".to_string());
        runtime
            .observe_active_contribution(
                &archived_path,
                &facet_contribution_from_flow_fields(&archived_fields),
            )
            .expect("observe archived IP contribution");
        runtime
            .observe_rotation(&archived_path, &active_path)
            .expect("rotate IP contribution");

        let mut active_fields = FlowFields::new();
        active_fields.insert("SRC_ADDR", "2001:db8:2::7".to_string());
        active_fields.insert("DST_ADDR", "192.0.2.20".to_string());
        runtime
            .observe_active_contribution(
                &active_path,
                &facet_contribution_from_flow_fields(&active_fields),
            )
            .expect("observe active IP contribution");

        let networks = [
            "10.0.0.0/8",
            "192.0.2.0/24",
            "2001:db8:1::/48",
            "2001:db8:2::/48",
            "0.0.0.0/0",
            "::/0",
        ]
        .map(|network| network.parse::<IpNet>().expect("valid test network"));

        assert_eq!(
            runtime
                .retained_ip_network_presence("SRC_ADDR", &networks)
                .expect("match source networks"),
            [true, false, false, true, true, true]
        );
        assert_eq!(
            runtime
                .retained_ip_network_presence("DST_ADDR", &networks)
                .expect("match destination networks"),
            [false, true, true, false, true, true]
        );
        assert_eq!(
            runtime
                .retained_ip_network_presence("PROTOCOL", &networks)
                .expect("reject non-IP facet"),
            [false; 6]
        );
    }

    #[test]
    fn runtime_retained_ip_network_presence_returns_no_match_for_an_empty_facet() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let runtime = FacetRuntime::new(tmp.path());
        let networks = [
            "0.0.0.0/0".parse::<IpNet>().expect("valid IPv4 network"),
            "::/0".parse::<IpNet>().expect("valid IPv6 network"),
        ];

        assert_eq!(
            runtime
                .retained_ip_network_presence("NEXT_HOP", &networks)
                .expect("match empty facet"),
            [false, false]
        );
    }

    #[test]
    fn incremental_active_updates_match_full_published_rebuild() {
        let mut state = FacetState::new();

        let mut first = FlowFields::new();
        first.insert("PROTOCOL", "17".to_string());
        first.insert("IN_IF", "10".to_string());
        first.insert("SRC_ADDR", "192.0.2.10".to_string());
        first.insert("SRC_AS_NAME", "AS15169 GOOGLE".to_string());

        let mut second = FlowFields::new();
        second.insert("PROTOCOL", "6".to_string());
        second.insert("IN_IF", "20".to_string());
        second.insert("SRC_ADDR", "2001:db8::1".to_string());
        second.insert("SRC_AS_NAME", "AS64512 EXAMPLE".to_string());

        assert!(apply_active_contribution(
            &mut state,
            "/tmp/a.journal",
            &facet_contribution_from_flow_fields(&first),
        ));
        assert!(apply_active_contribution(
            &mut state,
            "/tmp/b.journal",
            &facet_contribution_from_flow_fields(&second),
        ));

        let rebuilt = published_snapshot_from_archived_and_active_contributions(
            &state.archived_fields,
            &state.active_contributions,
        );

        for field in ["PROTOCOL", "IN_IF", "SRC_ADDR", "SRC_AS_NAME"] {
            let incremental = state
                .published
                .fields
                .get(field)
                .expect("incremental published field");
            let rebuilt_field = rebuilt.fields.get(field).expect("rebuilt published field");

            assert_eq!(incremental.total_values, rebuilt_field.total_values);
            assert_eq!(incremental.autocomplete, rebuilt_field.autocomplete);
            assert_eq!(
                incremental.values.iter().cloned().collect::<BTreeSet<_>>(),
                rebuilt_field
                    .values
                    .iter()
                    .cloned()
                    .collect::<BTreeSet<_>>(),
            );
        }
    }

    #[test]
    fn load_persisted_state_skips_oversized_file_without_full_read() {
        let tmp = tempfile::tempdir().expect("create temp dir");
        let state_path = tmp.path().join(FACET_STATE_FILE_NAME);
        // Use a sparse file so we exceed the cap without actually writing 128MiB.
        let oversized = (MAX_FACET_STATE_FILE_LEN as u64).saturating_add(1);
        let file = std::fs::File::create(&state_path).expect("create state file");
        file.set_len(oversized).expect("extend state file");
        drop(file);

        let metadata = std::fs::metadata(&state_path).expect("stat state file");
        assert!(
            metadata.len() > MAX_FACET_STATE_FILE_LEN as u64,
            "test setup must produce an oversized file"
        );

        let loaded = load_persisted_state(&state_path);
        assert!(
            loaded.is_none(),
            "oversized facet state file must be skipped, not loaded"
        );
    }

    #[test]
    #[ignore = "manual production-data facet allocative profiler"]
    fn stress_profile_live_archived_facet_allocative_breakdown() {
        let base_dir = std::env::var_os("NETFLOW_PROFILE_BASE_DIR")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("/var/cache/netdata/flows"));
        let runtime = FacetRuntime::new(&base_dir);
        let state = runtime.state.lock().expect("lock facet state");

        let archived_total = size_of_unique_allocated_data(&state.archived_fields);
        let archived_paths = size_of_unique_allocated_data(&state.indexed_archived_paths);
        let published = size_of_unique_allocated_data(&state.published);

        eprintln!(
            "facet allocative totals: archived_fields={} archived_paths={} published={}",
            archived_total, archived_paths, published
        );

        let mut fields = state
            .archived_fields
            .iter()
            .map(|(field, store)| {
                let kind = match store {
                    FacetStore::Text(_) => "text",
                    FacetStore::DenseU8(_) => "dense_u8",
                    FacetStore::DenseU16(_) => "dense_u16",
                    FacetStore::SparseU32(_) => "sparse_u32",
                    FacetStore::SparseU64(_) => "sparse_u64",
                    FacetStore::IpAddr(_) => "ip_addr",
                };
                (
                    field.clone(),
                    kind,
                    store.len(),
                    store.estimated_heap_bytes(),
                    size_of_unique_allocated_data(store),
                )
            })
            .collect::<Vec<_>>();
        fields.sort_by(|left, right| right.4.cmp(&left.4));

        for (field, kind, len, estimated, allocative_bytes) in fields.into_iter().take(20) {
            eprintln!(
                "field={} kind={} values={} estimated={} allocative={}",
                field, kind, len, estimated, allocative_bytes
            );
        }
    }

    #[test]
    #[ignore = "manual production-data sidecar retention metadata benchmark"]
    fn stress_profile_live_sidecar_retention_metadata() {
        let base_dir = std::env::var_os("NETFLOW_PROFILE_BASE_DIR")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("/var/cache/netdata/flows"));
        let rounds = std::env::var("NETFLOW_SIDECAR_BENCH_ROUNDS")
            .ok()
            .and_then(|value| value.parse::<usize>().ok())
            .filter(|rounds| *rounds > 0)
            .unwrap_or(10);
        let mut pending = vec![base_dir];
        let mut journal_paths = Vec::new();
        while let Some(directory) = pending.pop() {
            for entry in fs::read_dir(&directory)
                .unwrap_or_else(|error| panic!("read {}: {error}", directory.display()))
            {
                let entry = entry.expect("read directory entry");
                let file_type = entry.file_type().expect("read directory entry type");
                let path = entry.path();
                if file_type.is_dir() {
                    pending.push(path);
                } else if path
                    .extension()
                    .is_some_and(|extension| extension == "journal")
                {
                    journal_paths.push(path);
                }
            }
        }
        assert!(!journal_paths.is_empty(), "no journal files to benchmark");

        let sidecar_fields = FACET_FIELD_SPECS
            .iter()
            .filter(|spec| spec.uses_sidecar)
            .count();
        let metadata_calls = journal_paths.len().saturating_mul(sidecar_fields);
        let mut elapsed = Vec::with_capacity(rounds);
        let mut measured_bytes = None;
        for _ in 0..rounds {
            let started = std::time::Instant::now();
            let bytes = journal_paths.iter().fold(0_u64, |total, path| {
                total.saturating_add(
                    sidecar::journal_sidecar_bytes(path).expect("measure journal sidecars"),
                )
            });
            elapsed.push(started.elapsed());
            match measured_bytes {
                Some(previous) => assert_eq!(bytes, previous, "sidecar bytes changed during run"),
                None => measured_bytes = Some(bytes),
            }
        }
        elapsed.sort_unstable();
        let min = elapsed[0];
        let median = elapsed[elapsed.len() / 2];
        let max = elapsed[elapsed.len() - 1];
        let median_ns_per_call = if metadata_calls == 0 {
            0
        } else {
            median.as_nanos() / metadata_calls as u128
        };

        eprintln!(
            "sidecar retention metadata: journals={} fields={} calls_per_round={} \
             artifact_bytes={} rounds={} min_us={} median_us={} max_us={} median_ns_per_call={}",
            journal_paths.len(),
            sidecar_fields,
            metadata_calls,
            measured_bytes.unwrap_or(0),
            rounds,
            min.as_micros(),
            median.as_micros(),
            max.as_micros(),
            median_ns_per_call,
        );
    }
}
