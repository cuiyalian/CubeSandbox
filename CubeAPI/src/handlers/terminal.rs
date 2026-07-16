// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use axum::{
    extract::{
        ws::{Message as ClientMessage, WebSocket, WebSocketUpgrade},
        Path, Query, State,
    },
    http::{uri::Authority, HeaderMap, HeaderValue, Method, StatusCode},
    response::IntoResponse,
    Json,
};
use chrono::{Duration as ChronoDuration, Utc};
use futures::{Sink, SinkExt, StreamExt};
use serde::Deserialize;
use serde_json::Value;
use std::time::Duration;
use tokio_tungstenite::{
    connect_async,
    tungstenite::{client::IntoClientRequest, Message as UpstreamMessage},
};
use uuid::Uuid;

use crate::{
    error::{AppError, AppResult},
    logging::{LogEvent, LogLevel},
    models::{
        ApiError, SandboxContainer, SandboxState, TerminalSessionRequest, TerminalSessionResponse,
    },
    state::{AppState, TerminalTicket},
};
use dashmap::DashMap;

const TERMINAL_TICKET_TTL_SECS: i64 = 60;
const TERMINAL_WS_MAX_MESSAGE_SIZE: usize = 256 * 1024;
const TERMINAL_UPSTREAM_CLOSE_TIMEOUT_SECS: u64 = 15;
const SESSION_HEADER: &str = "x-session-token";
const TERMINAL_OPERATOR_HEADER: &str = "X-Cube-Terminal-Operator";
const TERMINAL_CONNECTION_LOST_MESSAGE: &str = "terminal connection lost; reconnect to try again";

#[derive(Debug, Deserialize)]
pub struct TerminalWsQuery {
    pub ticket: String,
}

enum AuthCredential {
    Bearer(String),
    ApiKey(String),
}

#[utoipa::path(
    post,
    tag = "terminal",
    path = "/sandboxes/{sandboxID}/terminal/sessions",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier")
    ),
    request_body = TerminalSessionRequest,
    responses(
        (status = 201, description = "Short-lived WebSocket terminal ticket", body = TerminalSessionResponse),
        (status = 401, description = "Unauthorized", body = ApiError),
        (status = 404, description = "Sandbox not found", body = ApiError),
        (status = 409, description = "Sandbox or container is not running", body = ApiError)
    )
)]
pub async fn create_terminal_session(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    headers: HeaderMap,
    Json(body): Json<TerminalSessionRequest>,
) -> AppResult<impl IntoResponse> {
    let operator = authorize_terminal_request(
        &state,
        &headers,
        &format!("/cubeapi/v1/sandboxes/{}/terminal/sessions", sandbox_id),
        Method::POST,
    )
    .await?;

    let detail = state.services.sandboxes.get_sandbox(&sandbox_id).await?;
    if detail.state != SandboxState::Running {
        return Err(AppError::Conflict(format!(
            "sandbox {} is not running",
            sandbox_id
        )));
    }

    let requested_container = body
        .container_id
        .as_deref()
        .map(str::trim)
        .filter(|v| !v.is_empty());
    let container_id =
        select_terminal_container(&sandbox_id, &detail.containers, requested_container)?;

    let session_id = Uuid::new_v4().to_string();
    let ticket = Uuid::new_v4().simple().to_string();
    let request_id = Uuid::new_v4().to_string();
    let expires_at = Utc::now() + ChronoDuration::seconds(TERMINAL_TICKET_TTL_SECS);
    state.terminal_tickets.insert(
        ticket.clone(),
        TerminalTicket {
            sandbox_id: sandbox_id.clone(),
            container_id: Some(container_id),
            session_id: session_id.clone(),
            request_id,
            operator: operator.clone(),
            expires_at,
        },
    );

    state
        .logger
        .log(
            LogEvent::new(LogLevel::Info, "terminal.ticket.created")
                .field("sandbox_id", &sandbox_id)
                .field("session_id", &session_id)
                .field("operator", &operator),
        )
        .await;

    Ok((
        StatusCode::CREATED,
        Json(TerminalSessionResponse {
            session_id,
            ticket: ticket.clone(),
            websocket_url: format!(
                "/cubeapi/v1/sandboxes/{}/terminal/ws?ticket={}",
                sandbox_id, ticket
            ),
            expires_at,
        }),
    ))
}

#[utoipa::path(
    get,
    tag = "terminal",
    path = "/sandboxes/{sandboxID}/terminal/ws",
    params(
        ("sandboxID" = String, Path, description = "Sandbox identifier"),
        ("ticket" = String, Query, description = "Short-lived one-time terminal ticket")
    ),
    responses(
        (status = 101, description = "WebSocket upgrade"),
        (status = 401, description = "Invalid or expired ticket", body = ApiError),
        (status = 403, description = "WebSocket Origin is not allowed", body = ApiError)
    )
)]
pub async fn terminal_ws(
    State(state): State<AppState>,
    Path(sandbox_id): Path<String>,
    Query(params): Query<TerminalWsQuery>,
    headers: HeaderMap,
    ws: WebSocketUpgrade,
) -> AppResult<impl IntoResponse> {
    if !terminal_origin_allowed(&headers) {
        return Err(AppError::Forbidden(
            "terminal websocket origin is not allowed".to_string(),
        ));
    }

    let ticket = take_terminal_ticket(
        state.terminal_tickets.as_ref(),
        &params.ticket,
        &sandbox_id,
        Utc::now(),
    )?;

    Ok(ws
        .max_message_size(TERMINAL_WS_MAX_MESSAGE_SIZE)
        .on_upgrade(move |socket| proxy_terminal_ws(state, ticket, socket)))
}

fn terminal_origin_allowed(headers: &HeaderMap) -> bool {
    let Some(origin) = headers
        .get("origin")
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|value| !value.is_empty())
    else {
        return false;
    };
    let Some(host) = headers
        .get("host")
        .and_then(|value| value.to_str().ok())
        .map(str::trim)
        .filter(|value| !value.is_empty())
    else {
        return false;
    };

    let Ok(origin_url) = reqwest::Url::parse(origin) else {
        return false;
    };
    if !matches!(origin_url.scheme(), "http" | "https") {
        return false;
    }
    let Some(origin_host) = origin_url.host_str() else {
        return false;
    };
    let Ok(host_authority) = host.parse::<Authority>() else {
        return false;
    };
    if !origin_host.eq_ignore_ascii_case(host_authority.host()) {
        return false;
    }
    true
}

fn take_terminal_ticket(
    tickets: &DashMap<String, TerminalTicket>,
    ticket_value: &str,
    sandbox_id: &str,
    now: chrono::DateTime<Utc>,
) -> AppResult<TerminalTicket> {
    let Some((_, ticket)) = tickets.remove(ticket_value) else {
        return Err(AppError::Unauthorized(
            "terminal ticket is invalid or already used".to_string(),
        ));
    };
    if ticket.sandbox_id != sandbox_id {
        return Err(AppError::Unauthorized(
            "terminal ticket does not match sandbox".to_string(),
        ));
    }
    if ticket.expires_at <= now {
        return Err(AppError::Unauthorized(
            "terminal ticket has expired".to_string(),
        ));
    }
    Ok(ticket)
}

fn select_terminal_container(
    sandbox_id: &str,
    containers: &[SandboxContainer],
    requested: Option<&str>,
) -> AppResult<String> {
    if let Some(container_id) = requested {
        let Some(container) = containers.iter().find(|c| c.container_id == container_id) else {
            return Err(AppError::NotFound(format!(
                "container {} not found",
                container_id
            )));
        };
        if container.state != "running" {
            return Err(AppError::Conflict(format!(
                "container {} is not running",
                container_id
            )));
        }
        return Ok(container.container_id.clone());
    }

    containers
        .iter()
        .find(|c| c.state == "running" && (c.kind == "sandbox" || c.container_id == sandbox_id))
        .or_else(|| containers.iter().find(|c| c.state == "running"))
        .map(|c| c.container_id.clone())
        .ok_or_else(|| {
            AppError::Conflict("no running container available for terminal".to_string())
        })
}

async fn proxy_terminal_ws(state: AppState, ticket: TerminalTicket, mut socket: WebSocket) {
    let session_id = ticket.session_id.clone();
    let sandbox_id = ticket.sandbox_id.clone();
    let container_id = ticket.container_id.clone().unwrap_or_default();
    let operator = ticket.operator.clone();

    log_terminal_access(
        &state,
        "terminal.opened",
        &sandbox_id,
        &container_id,
        &session_id,
        &operator,
        None,
    )
    .await;

    let upstream_url = match build_cubemaster_terminal_url(&state, &ticket) {
        Ok(url) => url,
        Err(err) => {
            tracing::error!(error = %err, "failed to build CubeMaster terminal URL");
            send_terminal_ws_error(
                &mut socket,
                &session_id,
                "failed to build terminal upstream URL",
            )
            .await;
            log_terminal_access(
                &state,
                "terminal.closed",
                &sandbox_id,
                &container_id,
                &session_id,
                &operator,
                Some("upstream_url_error"),
            )
            .await;
            return;
        }
    };

    let upstream_request = match build_cubemaster_terminal_request(&upstream_url, &operator) {
        Ok(request) => request,
        Err(err) => {
            tracing::error!(error = %err, url = %upstream_url, "failed to build CubeMaster terminal websocket request");
            send_terminal_ws_error(
                &mut socket,
                &session_id,
                "failed to build terminal upstream request",
            )
            .await;
            log_terminal_access(
                &state,
                "terminal.closed",
                &sandbox_id,
                &container_id,
                &session_id,
                &operator,
                Some("upstream_request_error"),
            )
            .await;
            return;
        }
    };

    let upstream = match connect_async(upstream_request).await {
        Ok((stream, _)) => stream,
        Err(err) => {
            tracing::error!(error = %err, url = %upstream_url, "failed to connect CubeMaster terminal websocket");
            send_terminal_ws_error(
                &mut socket,
                &session_id,
                "failed to connect terminal upstream",
            )
            .await;
            log_terminal_access(
                &state,
                "terminal.closed",
                &sandbox_id,
                &container_id,
                &session_id,
                &operator,
                Some("upstream_connect_error"),
            )
            .await;
            return;
        }
    };

    let (mut client_tx, mut client_rx) = socket.split();
    let (mut upstream_tx, mut upstream_rx) = upstream.split();

    let client_to_upstream = async {
        while let Some(message) = client_rx.next().await {
            let message = match message {
                Ok(message) => message,
                Err(err) => {
                    tracing::debug!(error = %err, "terminal websocket read from client failed");
                    break;
                }
            };
            let upstream_message = match message {
                ClientMessage::Text(text) => UpstreamMessage::Text(text),
                ClientMessage::Binary(data) => UpstreamMessage::Binary(data),
                ClientMessage::Ping(data) => UpstreamMessage::Ping(data),
                ClientMessage::Pong(data) => UpstreamMessage::Pong(data),
                ClientMessage::Close(_) => {
                    let _ = upstream_tx.send(UpstreamMessage::Close(None)).await;
                    break;
                }
            };
            if upstream_tx.send(upstream_message).await.is_err() {
                break;
            }
        }
    };

    let upstream_to_client = async {
        while let Some(message) = upstream_rx.next().await {
            let message = match message {
                Ok(message) => message,
                Err(err) => {
                    tracing::debug!(error = %err, "terminal websocket read from CubeMaster failed");
                    send_terminal_client_error(
                        &mut client_tx,
                        &session_id,
                        TERMINAL_CONNECTION_LOST_MESSAGE,
                    )
                    .await;
                    return "upstream_read_error";
                }
            };
            let client_message = match message {
                UpstreamMessage::Text(text) => ClientMessage::Text(text),
                UpstreamMessage::Binary(data) => ClientMessage::Binary(data),
                UpstreamMessage::Ping(data) => ClientMessage::Ping(data),
                UpstreamMessage::Pong(data) => ClientMessage::Pong(data),
                UpstreamMessage::Close(_) => {
                    let _ = client_tx.send(ClientMessage::Close(None)).await;
                    return "upstream_closed";
                }
                UpstreamMessage::Frame(_) => continue,
            };
            if client_tx.send(client_message).await.is_err() {
                return "client_write_error";
            }
        }
        "upstream_closed"
    };

    tokio::pin!(client_to_upstream);
    tokio::pin!(upstream_to_client);

    let close_reason = tokio::select! {
        _ = &mut client_to_upstream => {
            let _ = tokio::time::timeout(
                Duration::from_secs(TERMINAL_UPSTREAM_CLOSE_TIMEOUT_SECS),
                &mut upstream_to_client,
            ).await;
            "client_closed"
        },
        reason = &mut upstream_to_client => reason,
    };

    log_terminal_access(
        &state,
        "terminal.closed",
        &sandbox_id,
        &container_id,
        &session_id,
        &operator,
        Some(close_reason),
    )
    .await;
}

async fn log_terminal_access(
    state: &AppState,
    event: &str,
    sandbox_id: &str,
    container_id: &str,
    session_id: &str,
    operator: &str,
    close_reason: Option<&str>,
) {
    let mut log_event = LogEvent::new(LogLevel::Info, event)
        .field("sandbox_id", sandbox_id)
        .field("container_id", container_id)
        .field("session_id", session_id)
        .field("operator", operator);
    if let Some(reason) = close_reason {
        log_event = log_event.field("close_reason", reason);
    }
    state.logger.log(log_event).await;
}

async fn send_terminal_ws_error(socket: &mut WebSocket, session_id: &str, message: &str) {
    let payload = terminal_error_payload(session_id, message);
    let _ = socket.send(ClientMessage::Text(payload)).await;
    let _ = socket.send(ClientMessage::Close(None)).await;
}

async fn send_terminal_client_error<S>(sink: &mut S, session_id: &str, message: &str)
where
    S: Sink<ClientMessage> + Unpin,
{
    let _ = sink
        .send(ClientMessage::Text(terminal_error_payload(
            session_id, message,
        )))
        .await;
    let _ = sink.send(ClientMessage::Close(None)).await;
}

fn terminal_error_payload(session_id: &str, message: &str) -> String {
    serde_json::json!({
        "type": "error",
        "message": message,
        "sessionID": session_id,
    })
    .to_string()
}

fn build_cubemaster_terminal_url(
    state: &AppState,
    ticket: &TerminalTicket,
) -> anyhow::Result<reqwest::Url> {
    let mut url = reqwest::Url::parse(&state.config.cubemaster_url)?;
    let ws_scheme = match url.scheme() {
        "https" => "wss",
        _ => "ws",
    };
    url.set_scheme(ws_scheme)
        .map_err(|_| anyhow::anyhow!("invalid CubeMaster URL scheme"))?;
    url.set_path("/cube/sandbox/terminal");
    {
        let mut query = url.query_pairs_mut();
        query
            .append_pair("request_id", &ticket.request_id)
            .append_pair("sandbox_id", &ticket.sandbox_id)
            .append_pair("session_id", &ticket.session_id)
            .append_pair("instance_type", &state.config.instance_type);
        if let Some(container_id) = ticket.container_id.as_deref() {
            query.append_pair("container_id", container_id);
        }
    }
    Ok(url)
}

fn build_cubemaster_terminal_request(
    url: &reqwest::Url,
    operator: &str,
) -> anyhow::Result<tokio_tungstenite::tungstenite::handshake::client::Request> {
    let mut request = url.as_str().into_client_request()?;
    let origin = build_cubemaster_terminal_origin(url)?;
    request
        .headers_mut()
        .insert("Origin", HeaderValue::from_str(&origin)?);
    if let Some(operator) = terminal_operator_header_value(operator) {
        request
            .headers_mut()
            .insert(TERMINAL_OPERATOR_HEADER, operator);
    }
    Ok(request)
}

fn terminal_operator_header_value(operator: &str) -> Option<HeaderValue> {
    let sanitized: String = operator
        .trim()
        .chars()
        .filter(|c| c.is_ascii_graphic() || *c == ' ')
        .take(128)
        .collect::<String>()
        .trim()
        .to_string();
    if sanitized.is_empty() {
        None
    } else {
        HeaderValue::from_str(&sanitized).ok()
    }
}

fn build_cubemaster_terminal_origin(url: &reqwest::Url) -> anyhow::Result<String> {
    let scheme = match url.scheme() {
        "wss" => "https",
        "ws" => "http",
        other => anyhow::bail!("invalid terminal websocket scheme: {}", other),
    };
    let host = url
        .host_str()
        .ok_or_else(|| anyhow::anyhow!("terminal websocket URL is missing host"))?;
    let host = match url.port() {
        Some(port) => format!("{}:{}", host, port),
        None => host.to_string(),
    };
    Ok(format!("{}://{}", scheme, host))
}

async fn authorize_terminal_request(
    state: &AppState,
    headers: &HeaderMap,
    request_path: &str,
    request_method: Method,
) -> AppResult<String> {
    let callback_url = match state.config.auth_callback_url.as_deref() {
        Some(url) if !url.is_empty() => url,
        _ => return Ok("anonymous".to_string()),
    };

    if let Some(username) = validate_webui_session(state, headers).await? {
        return Ok(username);
    }

    let credential = extract_credential(headers).ok_or_else(|| {
        AppError::Unauthorized(
            "Missing authentication: provide a WebUI session, Bearer token, or X-API-Key"
                .to_string(),
        )
    })?;

    let req_builder = state
        .http_client
        .post(callback_url)
        .header("X-Request-Path", request_path)
        .header("X-Request-Method", request_method.as_str());

    let (req_builder, fallback_operator) = match credential {
        AuthCredential::Bearer(token) => (
            req_builder.header("Authorization", format!("Bearer {}", token)),
            "bearer".to_string(),
        ),
        AuthCredential::ApiKey(key) => (
            req_builder.header("X-API-Key", key.as_str()),
            "api_key".to_string(),
        ),
    };

    let callback_resp = req_builder.send().await.map_err(|e| {
        tracing::error!(error = %e, callback_url = %callback_url, "auth callback request failed");
        AppError::Unauthorized("Authentication callback is unreachable".to_string())
    })?;

    let status = callback_resp.status();
    let operator_from_headers = terminal_operator_from_headers(callback_resp.headers());
    let callback_body = callback_resp.text().await.unwrap_or_default();

    if status.as_u16() == 200 {
        Ok(operator_from_headers
            .or_else(|| terminal_operator_from_body(&callback_body))
            .unwrap_or(fallback_operator))
    } else {
        Err(AppError::Unauthorized(
            "Authentication rejected by callback".to_string(),
        ))
    }
}

async fn validate_webui_session(
    state: &AppState,
    headers: &HeaderMap,
) -> AppResult<Option<String>> {
    let Some(store) = &state.agenthub_store else {
        return Ok(None);
    };
    let Some(token) = headers
        .get(SESSION_HEADER)
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|v| !v.is_empty())
    else {
        return Ok(None);
    };

    store
        .validate_session(token)
        .await
        .map_err(|e| AppError::Internal(anyhow::anyhow!("failed to validate session: {}", e)))
}

fn extract_credential(headers: &HeaderMap) -> Option<AuthCredential> {
    if let Some(token) = headers
        .get("Authorization")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.strip_prefix("Bearer "))
        .map(str::trim)
        .filter(|v| !v.is_empty())
    {
        return Some(AuthCredential::Bearer(token.to_string()));
    }
    headers
        .get("X-API-Key")
        .and_then(|v| v.to_str().ok())
        .map(str::trim)
        .filter(|v| !v.is_empty())
        .map(|v| AuthCredential::ApiKey(v.to_string()))
}

fn terminal_operator_from_headers(headers: &HeaderMap) -> Option<String> {
    ["x-operator", "x-authenticated-user", "x-user", "x-username"]
        .iter()
        .find_map(|name| {
            headers
                .get(*name)
                .and_then(|v| v.to_str().ok())
                .and_then(non_empty_terminal_operator)
        })
}

fn terminal_operator_from_body(body: &str) -> Option<String> {
    let value: Value = serde_json::from_str(body).ok()?;
    match value {
        Value::String(s) => non_empty_terminal_operator(&s),
        Value::Object(map) => ["operator", "username", "user", "subject", "sub"]
            .iter()
            .find_map(|key| {
                map.get(*key)
                    .and_then(Value::as_str)
                    .and_then(non_empty_terminal_operator)
            }),
        _ => None,
    }
}

fn non_empty_terminal_operator(raw: &str) -> Option<String> {
    let value = raw.trim();
    if value.is_empty() {
        None
    } else {
        Some(value.chars().take(128).collect())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use async_trait::async_trait;
    use std::sync::{Arc, Mutex};

    struct CaptureLogger {
        events: Arc<Mutex<Vec<LogEvent>>>,
    }

    #[async_trait]
    impl crate::logging::Logger for CaptureLogger {
        async fn log(&self, event: LogEvent) {
            self.events.lock().unwrap().push(event);
        }

        fn name(&self) -> &'static str {
            "capture"
        }
    }

    fn ticket(sandbox_id: &str, expires_at: chrono::DateTime<Utc>) -> TerminalTicket {
        TerminalTicket {
            sandbox_id: sandbox_id.to_string(),
            container_id: Some(format!("{}-container", sandbox_id)),
            session_id: "session-1".to_string(),
            request_id: "request-1".to_string(),
            operator: "operator-1".to_string(),
            expires_at,
        }
    }

    fn container(id: &str, kind: &str, state: &str) -> SandboxContainer {
        SandboxContainer {
            container_id: id.to_string(),
            name: id.to_string(),
            status: if state == "running" { 1 } else { 0 },
            state: state.to_string(),
            image: "test-image".to_string(),
            kind: kind.to_string(),
        }
    }

    #[test]
    fn select_terminal_container_prefers_primary_running_container() {
        let containers = vec![
            container("sidecar", "helper", "running"),
            container("sandbox-1", "sandbox", "running"),
        ];

        let selected = select_terminal_container("sandbox-1", &containers, None).unwrap();

        assert_eq!(selected, "sandbox-1");
    }

    #[test]
    fn select_terminal_container_rejects_when_metadata_is_empty() {
        let err = select_terminal_container("sandbox-1", &[], None)
            .expect_err("empty container metadata should be rejected");

        assert!(matches!(err, AppError::Conflict(_)));
    }

    #[test]
    fn select_terminal_container_rejects_without_running_container() {
        let containers = vec![
            container("sandbox-1", "sandbox", "paused"),
            container("sidecar", "helper", "stopped"),
        ];

        let err = select_terminal_container("sandbox-1", &containers, None)
            .expect_err("non-running containers should be rejected");

        assert!(
            matches!(err, AppError::Conflict(message) if message == "no running container available for terminal")
        );
    }

    #[test]
    fn select_terminal_container_rejects_missing_requested_container() {
        let containers = vec![container("sandbox-1", "sandbox", "running")];

        let err = select_terminal_container("sandbox-1", &containers, Some("missing"))
            .expect_err("missing container should be rejected");

        assert!(matches!(err, AppError::NotFound(_)));
    }

    #[test]
    fn select_terminal_container_rejects_non_running_requested_container() {
        let containers = vec![container("sandbox-1", "sandbox", "paused")];

        let err = select_terminal_container("sandbox-1", &containers, Some("sandbox-1"))
            .expect_err("paused container should be rejected");

        assert!(matches!(err, AppError::Conflict(_)));
    }

    #[test]
    fn extract_credential_prefers_bearer_token() {
        let mut headers = HeaderMap::new();
        headers.insert("Authorization", "Bearer token-1".parse().unwrap());
        headers.insert("X-API-Key", "key-1".parse().unwrap());

        let credential = extract_credential(&headers).expect("credential should be extracted");

        assert!(matches!(credential, AuthCredential::Bearer(token) if token == "token-1"));
    }

    #[test]
    fn extract_credential_accepts_api_key_without_bearer() {
        let mut headers = HeaderMap::new();
        headers.insert("X-API-Key", " key-1 ".parse().unwrap());

        let credential = extract_credential(&headers).expect("credential should be extracted");

        assert!(matches!(credential, AuthCredential::ApiKey(key) if key == "key-1"));
    }

    #[test]
    fn extract_credential_rejects_empty_or_non_bearer_headers() {
        let mut headers = HeaderMap::new();
        headers.insert("Authorization", "Basic token-1".parse().unwrap());
        headers.insert("X-API-Key", "   ".parse().unwrap());

        assert!(extract_credential(&headers).is_none());
    }

    #[test]
    fn terminal_operator_from_headers_prefers_explicit_identity() {
        let mut headers = HeaderMap::new();
        headers.insert("x-authenticated-user", " alice ".parse().unwrap());
        headers.insert("x-user", "bob".parse().unwrap());

        let operator = terminal_operator_from_headers(&headers);

        assert_eq!(operator.as_deref(), Some("alice"));
    }

    #[test]
    fn terminal_operator_from_body_accepts_common_identity_fields() {
        assert_eq!(
            terminal_operator_from_body(r#"{"username":"alice"}"#).as_deref(),
            Some("alice")
        );
        assert_eq!(
            terminal_operator_from_body(r#"{"operator":" operator-1 "}"#).as_deref(),
            Some("operator-1")
        );
        assert_eq!(
            terminal_operator_from_body(r#""subject-1""#).as_deref(),
            Some("subject-1")
        );
        assert!(terminal_operator_from_body(r#"{"ignored":"value"}"#).is_none());
    }

    #[test]
    fn build_cubemaster_terminal_request_sets_origin_and_operator_header() {
        let url = reqwest::Url::parse("ws://127.0.0.1:8089/cube/sandbox/terminal")
            .expect("URL should parse");

        let request =
            build_cubemaster_terminal_request(&url, "operator-1").expect("request should be built");

        assert_eq!(
            request
                .headers()
                .get("Origin")
                .and_then(|v| v.to_str().ok()),
            Some("http://127.0.0.1:8089")
        );
        assert_eq!(
            request
                .headers()
                .get(TERMINAL_OPERATOR_HEADER)
                .and_then(|v| v.to_str().ok()),
            Some("operator-1")
        );
    }

    #[test]
    fn terminal_operator_header_value_sanitizes_invalid_header_characters() {
        let value = terminal_operator_header_value(" alice\n bob ")
            .expect("sanitized operator should produce a header value");

        assert_eq!(value.to_str().ok(), Some("alice bob"));
        assert!(terminal_operator_header_value("\n\t").is_none());
    }

    #[test]
    fn terminal_origin_allowed_accepts_same_host_with_proxy_port_mismatch() {
        let mut headers = HeaderMap::new();
        headers.insert("host", "127.0.0.1:3000".parse().unwrap());
        headers.insert("origin", "http://127.0.0.1:3000".parse().unwrap());

        assert!(terminal_origin_allowed(&headers));

        // Port mismatch (e.g. Vite proxy) — same hostname is enough
        headers.insert("origin", "http://127.0.0.1:5173".parse().unwrap());
        assert!(terminal_origin_allowed(&headers));

        headers.insert("origin", "http://example.com:3000".parse().unwrap());
        assert!(!terminal_origin_allowed(&headers));
    }

    #[tokio::test]
    async fn log_terminal_access_records_metadata_only() {
        let events = Arc::new(Mutex::new(Vec::new()));
        let logger = CaptureLogger {
            events: events.clone(),
        };
        let state = AppState::new(
            crate::config::ServerConfig::default(),
            crate::logging::arc(logger),
        )
        .await;

        log_terminal_access(
            &state,
            "terminal.closed",
            "sandbox-1",
            "container-1",
            "session-1",
            "operator-1",
            Some("upstream_read_error"),
        )
        .await;

        let events = events.lock().unwrap();
        let event = events
            .first()
            .expect("terminal audit event should be logged");
        assert_eq!(event.event, "terminal.closed");
        assert_eq!(
            event.fields.get("operator").and_then(Value::as_str),
            Some("operator-1")
        );
        assert_eq!(
            event.fields.get("close_reason").and_then(Value::as_str),
            Some("upstream_read_error")
        );
        for sensitive_field in ["ticket", "command", "input", "data"] {
            assert!(!event.fields.contains_key(sensitive_field));
        }
    }

    #[test]
    fn terminal_origin_allowed_rejects_missing_or_invalid_headers() {
        let mut headers = HeaderMap::new();
        headers.insert("host", "127.0.0.1:3000".parse().unwrap());

        assert!(!terminal_origin_allowed(&headers));

        headers.insert("origin", "://bad".parse().unwrap());
        assert!(!terminal_origin_allowed(&headers));

        headers.remove("host");
        headers.insert("origin", "http://127.0.0.1:3000".parse().unwrap());
        assert!(!terminal_origin_allowed(&headers));
    }

    #[tokio::test]
    async fn build_cubemaster_terminal_url_maps_http_to_ws_and_preserves_query() {
        let mut config = crate::config::ServerConfig::default();
        config.cubemaster_url = "http://cubemaster.local:8089/base".to_string();
        let state = AppState::new(
            config,
            crate::logging::arc(crate::logging::noop::NoopLogger),
        )
        .await;
        let ticket = ticket("sandbox-1", Utc::now() + ChronoDuration::seconds(60));

        let url = build_cubemaster_terminal_url(&state, &ticket).expect("URL should build");

        assert_eq!(url.scheme(), "ws");
        assert_eq!(url.path(), "/cube/sandbox/terminal");
        assert_eq!(
            url.query_pairs()
                .find(|(key, _)| key == "sandbox_id")
                .map(|(_, value)| value.into_owned()),
            Some("sandbox-1".to_string())
        );
        assert_eq!(
            url.query_pairs()
                .find(|(key, _)| key == "container_id")
                .map(|(_, value)| value.into_owned()),
            Some("sandbox-1-container".to_string())
        );
    }

    #[test]
    fn build_cubemaster_terminal_origin_maps_websocket_schemes() {
        let ws = reqwest::Url::parse("ws://127.0.0.1:8089/cube/sandbox/terminal").unwrap();
        let wss = reqwest::Url::parse("wss://example.com/cube/sandbox/terminal").unwrap();

        assert_eq!(
            build_cubemaster_terminal_origin(&ws).unwrap(),
            "http://127.0.0.1:8089"
        );
        assert_eq!(
            build_cubemaster_terminal_origin(&wss).unwrap(),
            "https://example.com"
        );
    }

    #[test]
    fn terminal_websocket_message_size_is_bounded_for_terminal_io() {
        assert_eq!(TERMINAL_WS_MAX_MESSAGE_SIZE, 256 * 1024);
    }

    #[test]
    fn take_terminal_ticket_consumes_valid_ticket_once() {
        let tickets = DashMap::new();
        tickets.insert(
            "ticket-1".to_string(),
            ticket("sandbox-1", Utc::now() + ChronoDuration::seconds(60)),
        );

        let first = take_terminal_ticket(&tickets, "ticket-1", "sandbox-1", Utc::now()).unwrap();
        let second = take_terminal_ticket(&tickets, "ticket-1", "sandbox-1", Utc::now());

        assert_eq!(first.sandbox_id, "sandbox-1");
        assert!(matches!(second, Err(AppError::Unauthorized(_))));
    }

    #[test]
    fn take_terminal_ticket_rejects_mismatched_or_expired_ticket() {
        let tickets = DashMap::new();
        tickets.insert(
            "wrong-sandbox".to_string(),
            ticket("sandbox-1", Utc::now() + ChronoDuration::seconds(60)),
        );
        tickets.insert(
            "expired".to_string(),
            ticket("sandbox-1", Utc::now() - ChronoDuration::seconds(1)),
        );

        let mismatched = take_terminal_ticket(&tickets, "wrong-sandbox", "sandbox-2", Utc::now());
        let expired = take_terminal_ticket(&tickets, "expired", "sandbox-1", Utc::now());

        assert!(matches!(mismatched, Err(AppError::Unauthorized(_))));
        assert!(matches!(expired, Err(AppError::Unauthorized(_))));
        assert!(tickets.is_empty());
    }
}
