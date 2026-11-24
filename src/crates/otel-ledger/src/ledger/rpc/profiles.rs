//! The `otel-profiles` Function: wire types and the `OtelProfilesHandler`.
//!
//! The Function answers the capability query (`{"info": {}}`) only. Every
//! other request is rejected as a bad request until the query modes exist.

pub(crate) mod wire;

use async_trait::async_trait;
use netdata_plugin_protocol::FunctionDeclaration;
use netdata_plugin_types::HttpAccess;
use otel_bridge::function::{FunctionCallContext, FunctionHandler};

use wire::{InfoResponse, OtelProfilesRequest, OtelProfilesResponse, ProfilesMode};

/// The `otel-profiles` Function handler.
pub(crate) struct OtelProfilesHandler;

#[async_trait]
impl FunctionHandler for OtelProfilesHandler {
    type Request = OtelProfilesRequest;
    type Response = OtelProfilesResponse;

    async fn on_call(
        &self,
        _ctx: FunctionCallContext,
        req: Self::Request,
    ) -> netdata_plugin_error::Result<Self::Response> {
        match req.mode {
            ProfilesMode::Info => Ok(OtelProfilesResponse::Info(InfoResponse::default())),
        }
    }

    /// Advertise the function to the agent/Cloud: `global` (not scoped to one
    /// node), tagged `profiles`, accessible to signed-in users of the same
    /// space on a commercial plan (profiles are a paid feature, as traces
    /// are), with the SENSITIVE_DATA flag since profiles reveal process and
    /// function names.
    fn declaration(&self) -> FunctionDeclaration {
        let mut d = FunctionDeclaration::new("otel-profiles", "Query OpenTelemetry profiles");
        d.global = true;
        d.tags = Some("profiles".to_string());
        d.access = Some(
            HttpAccess::SIGNED_ID
                | HttpAccess::SAME_SPACE
                | HttpAccess::COMMERCIAL_SPACE
                | HttpAccess::SENSITIVE_DATA,
        );
        d
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn declaration_is_a_paid_sensitive_global_function() {
        let d = OtelProfilesHandler.declaration();
        assert_eq!(d.name, "otel-profiles");
        assert!(d.global);
        assert_eq!(d.tags.as_deref(), Some("profiles"));
        assert_eq!(
            d.access,
            Some(
                HttpAccess::SIGNED_ID
                    | HttpAccess::SAME_SPACE
                    | HttpAccess::COMMERCIAL_SPACE
                    | HttpAccess::SENSITIVE_DATA
            )
        );
    }
}
