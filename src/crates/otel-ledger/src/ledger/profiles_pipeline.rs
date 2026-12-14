//! The profiles binding — the twin of the traces binding in
//! [`super::traces_pipeline`]. It pre-spawns the shared
//! [`crate::indexer::Indexer`] for the **profiles** signal, whose indexing
//! operations run [`ng_index::index_profiles_file`] (the sample columns and
//! the per-file stack dictionary), and delegates the rest to
//! [`super::pipeline::build_pipeline`]. Only the signal, the handler, and the
//! GET shim differ.
//!
//! The handler is [`OtelProfilesHandler`] (`rpc/profiles/`), the
//! `otel-profiles` Function. Like the traces one it shares the chunk
//! cache (seqs are process-global, so `(seq, index)` keys never collide
//! across signals) and the download cache, and reads its active WALs
//! through its own [`WalPrefixes`](super::wal_prefix::WalPrefixes). As for
//! traces, a chunk indexer on the ledger shell indexes each new chunk of
//! the active WAL when the writer syncs, so a query rarely indexes one;
//! each chunk stays cached until its WAL's indexed file registers. Its GET shim
//! ([`super::rpc::patch_profiles_args_into_payload`]) synthesizes a payload
//! only for the literal `info` token; a GET without it reaches the bridge
//! with no payload, which deserializes `{}` into the default view.

use otel_bridge::config::LifecycleConfig;
use otel_bridge::function::{HandlerAdapter, RawFunctionHandler};
use otel_bridge::signals::Signal;
use std::sync::Arc;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;

use crate::event::PipelineResp;
use crate::indexer::{Indexer, IndexingOperations};
use file_lifecycle::ArgShim;
use file_lifecycle::Pipeline;
use file_lifecycle::chunk::ChunkCache;
use file_lifecycle::component::ComponentHandle;
use file_lifecycle::ipc::{CleanerRequest, CleanerResponse, UploaderRequest, UploaderResponse};
use file_lifecycle::remote_read::RemoteRead;
use file_lifecycle::storage::OpendalStorage;

use super::rpc::OtelProfilesHandler;

/// Minimum samples per chunk when indexing an active profiles WAL's prefix
/// at query time: the traces threshold
/// ([`super::traces_pipeline::TRACES_CHUNK_MIN_ENTRIES`]) and its reasoning —
/// every query indexes the un-chunked tail (up to this many rows, plus the
/// frame that crosses it) from scratch, so the threshold bounds that
/// per-request cost.
pub(crate) const PROFILES_CHUNK_MIN_ENTRIES: u64 = 4_096;

/// Build the profiles pipeline: spawn the shared [`Indexer`] for the profiles
/// signal, then delegate to [`super::pipeline::build_pipeline`] with a closure
/// that wires the [`OtelProfilesHandler`] and the profiles GET shim, with the
/// remote-read cache when storage is enabled.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn build_profiles_pipeline(
    signal: Signal,
    config: &LifecycleConfig,
    own_machine: file_registry::MachineId,
    seq_highwater_path: &std::path::Path,
    startup_op_timeout: std::time::Duration,
    cancel: &CancellationToken,
    cleaner: &mut ComponentHandle<CleanerRequest, CleanerResponse>,
    uploader: Option<&mut ComponentHandle<UploaderRequest, UploaderResponse>>,
    storage: Option<&OpendalStorage>,
    read_cache: Option<&file_cache::FileCache>,
    chunk_cache: Arc<ChunkCache>,
    prefixes: Arc<super::wal_prefix::WalPrefixes>,
    indexing_operations: &IndexingOperations,
    pipeline_tx: &mpsc::UnboundedSender<(Signal, PipelineResp)>,
) -> anyhow::Result<Pipeline> {
    // The profiles indexer: its indexing operations decode ng-flatten profile
    // frames (payload format 4) into a profiles SFST.
    let indexer = ComponentHandle::spawn::<Indexer>(
        (signal, indexing_operations.clone()),
        cancel.child_token(),
    );

    // Owned clones for the handler closure (the builder only borrows
    // `storage` for recovery): reading evicted files back needs the
    // storage client + the download cache every signal shares.
    let remote = match (storage, read_cache) {
        (Some(storage), Some(cache)) => Some(RemoteRead::new(storage.clone(), cache.clone())),
        _ => None,
    };

    super::pipeline::build_pipeline(
        signal,
        config,
        own_machine,
        seq_highwater_path,
        startup_op_timeout,
        cancel,
        cleaner,
        uploader,
        storage,
        indexer,
        pipeline_tx,
        move |registries| {
            let profiles_handler =
                OtelProfilesHandler::new(registries, chunk_cache, prefixes, remote);
            let handler: Arc<dyn RawFunctionHandler> =
                Arc::new(HandlerAdapter::new(profiles_handler));
            (
                handler,
                super::rpc::patch_profiles_args_into_payload as ArgShim,
            )
        },
    )
    .await
}
