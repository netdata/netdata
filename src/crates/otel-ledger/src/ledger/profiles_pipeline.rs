//! The profiles binding — the twin of the traces binding in
//! [`super::traces_pipeline`]. It pre-spawns the shared
//! [`crate::indexer::Indexer`] for the **profiles** signal, whose indexing
//! operations run [`ng_index::index_profiles_file`] (the sample columns and
//! the per-file stack dictionary), and delegates the rest to
//! [`super::pipeline::build_pipeline`]. Only the signal, the handler, and the
//! GET shim differ.
//!
//! The handler is [`OtelProfilesHandler`] (`rpc/profiles/`), the
//! `otel-profiles` Function. Its GET shim
//! ([`super::rpc::patch_profiles_args_into_payload`]) synthesizes a payload
//! only for the literal `info` token.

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
use file_lifecycle::component::ComponentHandle;
use file_lifecycle::ipc::{CleanerRequest, CleanerResponse, UploaderRequest, UploaderResponse};
use file_lifecycle::storage::OpendalStorage;

use super::rpc::OtelProfilesHandler;

/// Build the profiles pipeline: spawn the shared [`Indexer`] for the profiles
/// signal, then delegate to [`super::pipeline::build_pipeline`] with a closure
/// that wires the [`OtelProfilesHandler`] and the profiles GET shim.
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
    indexing_operations: &IndexingOperations,
    pipeline_tx: &mpsc::UnboundedSender<(Signal, PipelineResp)>,
) -> anyhow::Result<Pipeline> {
    // The profiles indexer: its indexing operations decode ng-flatten profile
    // frames (payload format 4) into a profiles SFST.
    let indexer = ComponentHandle::spawn::<Indexer>(
        (signal, indexing_operations.clone()),
        cancel.child_token(),
    );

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
        move |_registries| {
            let handler: Arc<dyn RawFunctionHandler> =
                Arc::new(HandlerAdapter::new(OtelProfilesHandler));
            (
                handler,
                super::rpc::patch_profiles_args_into_payload as ArgShim,
            )
        },
    )
    .await
}
