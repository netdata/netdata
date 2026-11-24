//! Wire types of the `otel-profiles` Function.

use serde::{Deserialize, Serialize};

/// Request param names accepted by this function, advertised to the UI in
/// [`InfoResponse`]: exactly the top-level keys.
pub const ACCEPTED_PARAMS: &[&str] = &["info"];

/// The strict empty object of the `{"info": {}}` selector.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct InfoParams {}

#[derive(Debug, Deserialize)]
struct RawOtelProfilesRequest {
    info: Option<InfoParams>,
}

/// What one `otel-profiles` call asks for.
#[derive(Debug, PartialEq, Eq)]
pub enum ProfilesMode {
    /// Capability discovery.
    Info,
}

/// A validated `otel-profiles` request.
#[derive(Debug, Deserialize)]
#[serde(try_from = "RawOtelProfilesRequest")]
pub struct OtelProfilesRequest {
    pub mode: ProfilesMode,
}

impl TryFrom<RawOtelProfilesRequest> for OtelProfilesRequest {
    type Error = String;

    fn try_from(raw: RawOtelProfilesRequest) -> Result<Self, Self::Error> {
        match raw.info {
            Some(InfoParams {}) => Ok(Self {
                mode: ProfilesMode::Info,
            }),
            None => Err("otel-profiles accepts only the `info` selector".to_string()),
        }
    }
}

#[derive(Debug, Serialize)]
#[serde(untagged)]
pub enum OtelProfilesResponse {
    Info(InfoResponse),
}

#[derive(Debug, Serialize)]
pub struct InfoResponse {
    /// The response's self-description: always `"info"`.
    pub mode: &'static str,
    /// This info response's own schema version.
    version: u32,
    status: u32,
    #[serde(rename = "type")]
    response_type: &'static str,
    has_history: bool,
    /// The netdata Functions protocol version, wired as `v`: always 3.
    #[serde(rename = "v")]
    protocol_version: u32,
    accepted_params: Vec<&'static str>,
    required_params: Vec<&'static str>,
    help: &'static str,
}

impl Default for InfoResponse {
    fn default() -> Self {
        Self {
            mode: "info",
            version: 1,
            status: 200,
            response_type: "profiles",
            has_history: true,
            protocol_version: 3,
            accepted_params: ACCEPTED_PARAMS.to_vec(),
            required_params: vec![],
            help: "Query and visualize OpenTelemetry profiles.",
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn info_selector_parses_and_anything_else_is_rejected() {
        let info: OtelProfilesRequest = serde_json::from_str(r#"{"info": {}}"#).unwrap();
        assert_eq!(info.mode, ProfilesMode::Info);
        assert!(serde_json::from_str::<OtelProfilesRequest>("{}").is_err());
        assert!(serde_json::from_str::<OtelProfilesRequest>(r#"{"info": {"x": 1}}"#).is_err());
    }

    #[test]
    fn info_response_shape() {
        let v = serde_json::to_value(InfoResponse::default()).unwrap();
        assert_eq!(
            v,
            serde_json::json!({
                "mode": "info",
                "version": 1,
                "status": 200,
                "type": "profiles",
                "has_history": true,
                "v": 3,
                "accepted_params": ["info"],
                "required_params": [],
                "help": "Query and visualize OpenTelemetry profiles.",
            })
        );
    }
}
