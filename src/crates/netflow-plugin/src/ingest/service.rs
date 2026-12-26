use super::*;
use journal_sdk_log_writer::{LogLifecycleEvent, LogLifecycleObserver};

mod init;
mod runtime;
mod tiers;

struct MaterializedTierWriters {
    minute_1: Log,
    minute_5: Log,
    hour_1: Log,
}

#[derive(Clone)]
struct FacetLifecycleObserver {
    runtime: Arc<crate::facet_runtime::FacetRuntime>,
    metrics: Arc<IngestMetrics>,
}

impl LogLifecycleObserver for FacetLifecycleObserver {
    fn on_event(&self, event: &LogLifecycleEvent) {
        match event {
            LogLifecycleEvent::Created { active, .. } => {
                if let Err(err) = self
                    .runtime
                    .observe_active_path_created(Path::new(active.path()))
                {
                    self.metrics
                        .facet_lifecycle_errors
                        .fetch_add(1, Ordering::Relaxed);
                    tracing::warn!("facet runtime active-file update failed: {}", err);
                }
            }
            LogLifecycleEvent::Rotated { archived, active } => {
                let archived_path = Path::new(archived.path());
                let active_path = Path::new(active.path());
                if let Err(err) = self.runtime.observe_rotation(archived_path, active_path) {
                    self.metrics
                        .facet_lifecycle_errors
                        .fetch_add(1, Ordering::Relaxed);
                    tracing::warn!("facet runtime rotation update failed: {}", err);
                }
            }
            // Rotation could not create the next file. Created follows once it can.
            LogLifecycleEvent::Archived { archived, .. } => {
                if let Err(err) = self.runtime.observe_archived(Path::new(archived.path())) {
                    self.metrics
                        .facet_lifecycle_errors
                        .fetch_add(1, Ordering::Relaxed);
                    tracing::warn!("facet runtime archived-file update failed: {}", err);
                }
            }
            LogLifecycleEvent::RetainedDeleted { files } => {
                let paths: Vec<PathBuf> = files.iter().map(|f| PathBuf::from(f.path())).collect();
                if let Err(err) = self.runtime.observe_deleted_paths(&paths) {
                    self.metrics
                        .facet_lifecycle_errors
                        .fetch_add(1, Ordering::Relaxed);
                    tracing::warn!("facet runtime retention update failed: {}", err);
                }
            }
        }
    }
}

impl MaterializedTierWriters {
    fn get_mut(&mut self, tier: TierKind) -> &mut Log {
        match tier {
            TierKind::Minute1 => &mut self.minute_1,
            TierKind::Minute5 => &mut self.minute_5,
            TierKind::Hour1 => &mut self.hour_1,
            TierKind::Raw => panic!("raw tier is not materialized"),
        }
    }

    fn sync_all(&mut self) -> Result<()> {
        self.minute_1.sync()?;
        self.minute_5.sync()?;
        self.hour_1.sync()?;
        Ok(())
    }

    /// Convert the tier writers into their commit workers. Array order must
    /// stay aligned with `MATERIALIZED_TIERS`: the enumerated index is the
    /// worker's handoff slot index on both sides of the protocol.
    fn into_workers(
        self,
        tier_flow_indexes: &Arc<RwLock<TierFlowIndexStore>>,
        facet_runtime: &Arc<crate::facet_runtime::FacetRuntime>,
        metrics: &Arc<IngestMetrics>,
        journal_host: &Arc<LocalJournalProvider>,
    ) -> Vec<super::tier_commit::TierWorker> {
        [
            (TierKind::Minute1, self.minute_1),
            (TierKind::Minute5, self.minute_5),
            (TierKind::Hour1, self.hour_1),
        ]
        .into_iter()
        .enumerate()
        .map(|(index, (tier, writer))| super::tier_commit::TierWorker {
            tier,
            index,
            writer,
            tier_flow_indexes: Arc::clone(tier_flow_indexes),
            facet_runtime: Arc::clone(facet_runtime),
            metrics: Arc::clone(metrics),
            journal_host: Arc::clone(journal_host),
            consecutive_sync_failures: 0,
        })
        .collect()
    }
}

pub(crate) struct IngestService {
    pub(super) cfg: PluginConfig,
    pub(super) metrics: Arc<IngestMetrics>,
    pub(super) decoders: FlowDecoders,
    pub(super) decoder_state_dir: PathBuf,
    pub(super) protected_decoder_state_namespaces: HashSet<DecoderStateNamespaceKey>,
    pub(super) last_decoder_state_persist_usec: u64,
    pub(super) raw_journal: Log,
    pub(super) journal_host: Arc<LocalJournalProvider>,
    /// `Some` until the commit workers spawn (the rebuild's inline flush path
    /// uses it); the workers own the tier `Log`s afterwards.
    tier_writers: Option<MaterializedTierWriters>,
    pub(super) tier_handoff: Arc<super::tier_commit::TierHandoffShared>,
    pub(super) tier_worker_handles: Vec<std::thread::JoinHandle<()>>,
    pub(super) tier_accumulators: HashMap<TierKind, TierAccumulator>,
    /// Refreshed under a write lock on the sync tick; production readers must
    /// use non-blocking reads and fall back to the previous sample on contention.
    pub(super) open_tiers: Arc<RwLock<OpenTierState>>,
    pub(super) tier_flow_indexes: Arc<RwLock<TierFlowIndexStore>>,
    pub(super) facet_runtime: Arc<crate::facet_runtime::FacetRuntime>,
    pub(super) routing_runtime: Option<DynamicRoutingRuntime>,
    pub(super) network_sources_runtime: Option<NetworkSourcesRuntime>,
    pub(super) encode_buf: JournalEncodeBuffer,
}
