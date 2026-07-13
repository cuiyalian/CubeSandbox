// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use serde::{de::Error as _, Deserialize, Deserializer};
use std::fmt;

/// One outbound Webhook subscription. Configure subscriptions as a JSON array
/// in `CUBE_API_WEBHOOK_ENDPOINTS`.
#[derive(Deserialize, Clone)]
pub struct WebhookEndpointConfig {
    #[serde(deserialize_with = "deserialize_webhook_url")]
    pub url: String,
    #[serde(default)]
    pub events: Vec<String>,
    #[serde(default, deserialize_with = "deserialize_webhook_secret")]
    pub secret: Option<String>,
}

impl fmt::Debug for WebhookEndpointConfig {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("WebhookEndpointConfig")
            .field("url", &self.url)
            .field("events", &self.events)
            .field("secret", &self.secret.as_ref().map(|_| "[REDACTED]"))
            .finish()
    }
}

fn deserialize_webhook_url<'de, D>(deserializer: D) -> Result<String, D::Error>
where
    D: Deserializer<'de>,
{
    let value = String::deserialize(deserializer)?;
    let url = reqwest::Url::parse(&value).map_err(D::Error::custom)?;
    if !matches!(url.scheme(), "http" | "https") {
        return Err(D::Error::custom("webhook URL must use http or https"));
    }
    if !url.username().is_empty() || url.password().is_some() {
        return Err(D::Error::custom(
            "webhook URL must not contain userinfo credentials",
        ));
    }
    Ok(value)
}

fn deserialize_webhook_secret<'de, D>(deserializer: D) -> Result<Option<String>, D::Error>
where
    D: Deserializer<'de>,
{
    let secret = Option::<String>::deserialize(deserializer)?;
    match secret {
        Some(value) if value.is_empty() => Ok(None),
        Some(value) if value.len() < 16 => {
            Err(D::Error::custom("webhook secret must be at least 16 bytes"))
        }
        other => Ok(other),
    }
}

#[derive(Debug, Deserialize, Clone)]
pub struct ServerConfig {
    /// Bind address, e.g. "0.0.0.0:3000". Env var: CUBE_API_BIND (default "0.0.0.0:3000")
    #[serde(default = "default_bind")]
    pub bind: String,

    /// Log level: trace | debug | info | warn | error
    #[serde(default = "default_log_level")]
    pub log_level: String,

    /// Tokio worker thread count (0 = number of CPU cores)
    #[serde(default = "default_worker_threads")]
    pub worker_threads: usize,

    /// Rate limit: max requests per second per API key
    #[serde(default = "default_rate_limit")]
    pub rate_limit_per_sec: u32,

    /// CubeMaster base URL, e.g. "http://10.0.0.1:8080". Env var: CUBE_MASTER_ADDR (default "http://127.0.0.1:8089")
    #[serde(default = "default_cubemaster_url")]
    pub cubemaster_url: String,

    /// Default instance_type sent to CubeMaster ("cubebox")
    #[serde(default = "default_instance_type")]
    pub instance_type: String,

    /// Domain returned in sandbox API responses (`domain` JSON field). Env: CUBE_API_SANDBOX_DOMAIN (default "cube.app")
    #[serde(default = "default_sandbox_domain")]
    pub sandbox_domain: String,

    /// Directory for rolling log files (default: <binary_dir>/log)
    #[serde(default = "default_log_dir")]
    pub log_dir: String,

    /// File log prefix, e.g. "cube-api" → "cube-api-2026-03-16.log"
    #[serde(default = "default_log_prefix")]
    pub log_prefix: String,

    /// Auth callback URL for HTTP authentication.
    ///
    /// When set, every request (except /health) must carry either:
    ///   - `Authorization: Bearer <token>`, or
    ///   - `X-API-Key: <key>`
    ///
    /// The middleware will POST to this URL with the credential headers plus:
    ///   - `X-Request-Path: <original request path>`
    ///   - `X-Request-Method: <HTTP method>` (e.g. GET, POST, DELETE, PATCH)
    ///
    /// An HTTP 200 response grants access; any other status code returns 401 to the client.
    ///
    /// **Security note**: Multiple HTTP methods (e.g. GET/POST/DELETE/PATCH) are mounted
    /// on the same path (e.g. `/templates/:id`). Callbacks that only whitelist by path
    /// cannot distinguish read from write/delete operations. Always validate both
    /// `X-Request-Path` **and** `X-Request-Method` in your callback implementation.
    ///
    /// When unset (default), all requests are allowed through without authentication.
    ///
    /// CLI flag: --auth-callback-url  |  Env var: AUTH_CALLBACK_URL
    #[serde(default)]
    pub auth_callback_url: Option<String>,

    /// Optional MySQL database URL used by AgentHub persistence.
    ///
    /// Env var: `DATABASE_URL`. When unset, built from `CUBE_SANDBOX_MYSQL_*`.
    /// Example: mysql://cube:cube_pass@127.0.0.1:3306/cube_mvp
    #[serde(default = "default_database_url")]
    pub database_url: Option<String>,

    /// Outbound Webhook subscriptions. An empty event list subscribes to every event.
    #[serde(default = "default_webhook_endpoints")]
    pub webhook_endpoints: Vec<WebhookEndpointConfig>,

    /// Maximum delivery attempts after the initial request.
    #[serde(default = "default_webhook_max_retries")]
    pub webhook_max_retries: usize,

    /// Per-attempt HTTP request timeout in milliseconds.
    #[serde(default = "default_webhook_timeout_ms")]
    pub webhook_timeout_ms: u64,

    /// Initial exponential-backoff delay in milliseconds.
    #[serde(default = "default_webhook_retry_base_ms")]
    pub webhook_retry_base_ms: u64,
}

fn default_bind() -> String {
    std::env::var("CUBE_API_BIND").unwrap_or_else(|_| "0.0.0.0:3000".to_string())
}
fn default_log_level() -> String {
    "info".to_string()
}
fn default_worker_threads() -> usize {
    16
}
fn default_rate_limit() -> u32 {
    100
}
fn default_cubemaster_url() -> String {
    std::env::var("CUBE_MASTER_ADDR").unwrap_or_else(|_| "http://127.0.0.1:8089".to_string())
}
fn default_instance_type() -> String {
    "cubebox".to_string()
}
fn default_sandbox_domain() -> String {
    std::env::var("CUBE_API_SANDBOX_DOMAIN").unwrap_or_else(|_| "cube.app".to_string())
}
fn default_log_dir() -> String {
    std::env::current_exe()
        .ok()
        .and_then(|p| p.parent().map(|d| d.join("log")))
        .map(|p| p.display().to_string())
        .unwrap_or_else(|| "./log".to_string())
}
fn default_log_prefix() -> String {
    "cube-api".to_string()
}
fn default_database_url() -> Option<String> {
    std::env::var("DATABASE_URL")
        .ok()
        .or_else(default_cube_sandbox_mysql_url)
}
fn default_webhook_endpoints() -> Vec<WebhookEndpointConfig> {
    let raw = match std::env::var("CUBE_API_WEBHOOK_ENDPOINTS") {
        Ok(value) if !value.trim().is_empty() => value,
        _ => return Vec::new(),
    };
    match parse_webhook_endpoints(&raw) {
        Ok(endpoints) => endpoints,
        Err(error) => {
            tracing::warn!(error = %error, "ignoring invalid CUBE_API_WEBHOOK_ENDPOINTS JSON");
            Vec::new()
        }
    }
}
fn parse_webhook_endpoints(raw: &str) -> Result<Vec<WebhookEndpointConfig>, serde_json::Error> {
    serde_json::from_str(raw)
}
fn default_webhook_max_retries() -> usize {
    std::env::var("CUBE_API_WEBHOOK_MAX_RETRIES")
        .ok()
        .and_then(|value| value.parse().ok())
        .unwrap_or(3)
}
fn default_webhook_timeout_ms() -> u64 {
    std::env::var("CUBE_API_WEBHOOK_TIMEOUT_MS")
        .ok()
        .and_then(|value| value.parse().ok())
        .unwrap_or(5_000)
}
fn default_webhook_retry_base_ms() -> u64 {
    std::env::var("CUBE_API_WEBHOOK_RETRY_BASE_MS")
        .ok()
        .and_then(|value| value.parse().ok())
        .unwrap_or(250)
}

fn default_cube_sandbox_mysql_url() -> Option<String> {
    let host = std::env::var("CUBE_SANDBOX_MYSQL_HOST").ok()?;
    let port = std::env::var("CUBE_SANDBOX_MYSQL_PORT").unwrap_or_else(|_| "3306".to_string());
    let user = std::env::var("CUBE_SANDBOX_MYSQL_USER").ok()?;
    let password = std::env::var("CUBE_SANDBOX_MYSQL_PASSWORD").ok()?;
    let database = std::env::var("CUBE_SANDBOX_MYSQL_DB").ok()?;

    Some(format!(
        "mysql://{}:{}@{}:{}/{}",
        user, password, host, port, database
    ))
}

impl ServerConfig {
    pub fn from_env() -> anyhow::Result<Self> {
        let _ = dotenvy::dotenv();
        let cfg = config::Config::builder()
            .add_source(config::Environment::default().separator("__"))
            .build()?
            .try_deserialize()?;
        Ok(cfg)
    }
}

impl Default for ServerConfig {
    fn default() -> Self {
        Self {
            bind: default_bind(),
            log_level: default_log_level(),
            worker_threads: default_worker_threads(),
            rate_limit_per_sec: default_rate_limit(),
            cubemaster_url: default_cubemaster_url(),
            instance_type: default_instance_type(),
            sandbox_domain: default_sandbox_domain(),
            log_dir: default_log_dir(),
            log_prefix: default_log_prefix(),
            auth_callback_url: None,
            database_url: default_database_url(),
            webhook_endpoints: default_webhook_endpoints(),
            webhook_max_retries: default_webhook_max_retries(),
            webhook_timeout_ms: default_webhook_timeout_ms(),
            webhook_retry_base_ms: default_webhook_retry_base_ms(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_multiple_webhook_endpoints_and_optional_fields() {
        let endpoints = parse_webhook_endpoints(
            r#"[
                {"url":"https://first.example/hooks","events":["sandbox.created"],"secret":"shared-secret-123"},
                {"url":"https://second.example/hooks"}
            ]"#,
        )
        .unwrap();

        assert_eq!(endpoints.len(), 2);
        assert_eq!(endpoints[0].events, ["sandbox.created"]);
        assert_eq!(endpoints[0].secret.as_deref(), Some("shared-secret-123"));
        let debug = format!("{:?}", endpoints[0]);
        assert!(debug.contains("[REDACTED]"));
        assert!(!debug.contains("shared-secret-123"));
        assert!(endpoints[1].events.is_empty());
        assert!(endpoints[1].secret.is_none());
    }

    #[test]
    fn rejects_invalid_webhook_endpoint_json() {
        assert!(parse_webhook_endpoints("not-json").is_err());
        assert!(parse_webhook_endpoints(r#"[{"events":[]}]"#).is_err());
        assert!(parse_webhook_endpoints(r#"[{"url":"ftp://example.com/hook"}]"#).is_err());
        assert!(
            parse_webhook_endpoints(r#"[{"url":"https://user:secret@example.com/hook"}]"#).is_err()
        );
        assert!(parse_webhook_endpoints(
            r#"[{"url":"https://example.com/hook","secret":"short"}]"#
        )
        .is_err());
        let endpoints =
            parse_webhook_endpoints(r#"[{"url":"https://example.com/hook","secret":""}]"#).unwrap();
        assert!(endpoints[0].secret.is_none());
    }
}
