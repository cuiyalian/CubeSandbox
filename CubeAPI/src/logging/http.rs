// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Asynchronous outbound Webhook backend for selected structured events.
//!
//! Callers must externally order [`Logger::log`] and [`Logger::flush`] calls.
//! A flush waits for events already queued on every endpoint worker, but does
//! not define ordering for log calls that execute concurrently with it.

use super::{LogEvent, Logger};
use async_trait::async_trait;
use bytes::Bytes;
use futures::future::join_all;
use hmac::{Hmac, Mac};
use rand::Rng;
use reqwest::StatusCode;
use sha2::Sha256;
use std::time::Duration;
use tokio::sync::{mpsc, oneshot};
use tracing::{error, warn};

use crate::config::WebhookEndpointConfig;

const MAX_DELIVERY_DURATION: Duration = Duration::from_secs(30);

/// Configuration for asynchronous Webhook delivery.
///
/// Each endpoint owns a bounded worker queue. HTTP attempts use `timeout`,
/// retries use exponential backoff based on `retry_base`, and `flush_timeout`
/// bounds how long shutdown waits for queued deliveries.
#[derive(Debug, Clone)]
pub struct HttpLoggerConfig {
    /// Webhook subscriptions, each backed by an independent worker.
    pub endpoints: Vec<WebhookEndpointConfig>,
    /// Retry attempts after the initial HTTP request.
    pub max_retries: usize,
    /// HTTP timeout applied to each delivery attempt.
    pub timeout: Duration,
    /// Base delay for exponential retry backoff.
    pub retry_base: Duration,
    /// Maximum queued events per endpoint before new events are dropped.
    pub queue_capacity: usize,
    /// Maximum time [`Logger::flush`] waits for all endpoint workers.
    pub flush_timeout: Duration,
}

impl Default for HttpLoggerConfig {
    fn default() -> Self {
        Self {
            endpoints: Vec::new(),
            max_retries: 3,
            timeout: Duration::from_secs(5),
            retry_base: Duration::from_millis(250),
            queue_capacity: 1024,
            flush_timeout: Duration::from_secs(30),
        }
    }
}

/// Asynchronous structured-event logger that delivers JSON to HTTP endpoints.
///
/// Logging serializes an event once and enqueues it without waiting for network
/// I/O. Each configured endpoint is isolated behind its own bounded worker.
#[derive(Clone)]
pub struct HttpLogger {
    workers: Vec<EndpointWorker>,
    flush_timeout: Duration,
}

#[derive(Clone)]
struct EndpointWorker {
    endpoint: WebhookEndpointConfig,
    label: String,
    tx: mpsc::Sender<Message>,
}

enum Message {
    Event(PreparedEvent),
    Flush(oneshot::Sender<()>),
}

#[derive(Clone, Copy)]
struct DeliveryConfig {
    max_retries: usize,
    retry_base: Duration,
    max_duration: Duration,
}

#[derive(Clone)]
struct PreparedEvent {
    event_name: String,
    payload: Bytes,
    timestamp: String,
}

impl HttpLogger {
    /// Creates the logger and spawns one Tokio worker task per endpoint.
    ///
    /// This must be called inside a Tokio runtime. Events are delivered in
    /// queue order for each endpoint; full endpoint queues drop new events
    /// without blocking other endpoints.
    pub fn new(config: HttpLoggerConfig) -> Self {
        let client = reqwest::Client::builder()
            .timeout(config.timeout)
            .redirect(reqwest::redirect::Policy::none())
            .build()
            .expect("webhook HTTP client configuration is valid");

        let delivery_config = DeliveryConfig {
            max_retries: config.max_retries,
            retry_base: config.retry_base,
            max_duration: MAX_DELIVERY_DURATION,
        };
        let flush_timeout = config.flush_timeout;
        let workers = config
            .endpoints
            .into_iter()
            .map(|endpoint| {
                let (tx, mut rx) = mpsc::channel(config.queue_capacity.max(1));
                let client = client.clone();
                let worker_endpoint = endpoint.clone();
                let label = endpoint_label(&endpoint.url);
                let worker_label = label.clone();
                tokio::spawn(async move {
                    while let Some(message) = rx.recv().await {
                        match message {
                            Message::Event(event) => {
                                deliver_to_endpoint(
                                    &client,
                                    delivery_config,
                                    &worker_endpoint,
                                    &worker_label,
                                    &event,
                                )
                                .await;
                            }
                            Message::Flush(reply) => {
                                let _ = reply.send(());
                            }
                        }
                    }
                });
                EndpointWorker {
                    endpoint,
                    label,
                    tx,
                }
            })
            .collect();

        Self {
            workers,
            flush_timeout,
        }
    }
}

fn subscribes(endpoint: &WebhookEndpointConfig, event: &str) -> bool {
    endpoint.events.is_empty() || endpoint.events.iter().any(|item| item == event)
}

async fn deliver_to_endpoint(
    client: &reqwest::Client,
    config: DeliveryConfig,
    endpoint: &WebhookEndpointConfig,
    endpoint_label: &str,
    prepared: &PreparedEvent,
) -> usize {
    let deadline = tokio::time::Instant::now() + config.max_duration;
    let signature = endpoint
        .secret
        .as_deref()
        .map(|secret| signature(secret, &prepared.payload));
    for attempt in 0..=config.max_retries {
        let mut request = client
            .post(endpoint.url.as_str())
            .header("content-type", "application/json")
            .header("x-cube-event", prepared.event_name.as_str())
            .header("x-cube-timestamp", prepared.timestamp.as_str())
            .body(prepared.payload.clone());
        if let Some(signature) = &signature {
            request = request.header("x-cube-signature-256", signature);
        }
        let response = match tokio::time::timeout_at(deadline, request.send()).await {
            Err(_) => {
                error!(url = %endpoint_label, event = %prepared.event_name, "webhook delivery exceeded total deadline");
                return attempt + 1;
            }
            Ok(result) => result,
        };
        match response {
            Ok(response) if response.status().is_success() => return attempt + 1,
            Ok(response) if !should_retry_status(response.status()) => {
                warn!(url = %endpoint_label, status = %response.status(), event = %prepared.event_name, "webhook delivery rejected without retry");
                return attempt + 1;
            }
            Ok(response) => {
                warn!(url = %endpoint_label, status = %response.status(), event = %prepared.event_name, attempt, "webhook delivery failed")
            }
            Err(error) => {
                warn!(url = %endpoint_label, error = %error.without_url(), event = %prepared.event_name, attempt, "webhook delivery request failed")
            }
        }
        if attempt < config.max_retries
            && tokio::time::timeout_at(
                deadline,
                tokio::time::sleep(retry_delay(config.retry_base, attempt)),
            )
            .await
            .is_err()
        {
            error!(url = %endpoint_label, event = %prepared.event_name, "webhook delivery exceeded total deadline");
            return attempt + 1;
        }
    }
    error!(url = %endpoint_label, event = %prepared.event_name, "webhook delivery exhausted retries");
    config.max_retries.saturating_add(1)
}

fn endpoint_label(value: &str) -> String {
    let Ok(mut url) = reqwest::Url::parse(value) else {
        return "<invalid webhook URL>".to_string();
    };
    let _ = url.set_username("");
    let _ = url.set_password(None);
    url.set_query(None);
    url.set_fragment(None);
    url.to_string()
}

fn retry_delay(base: Duration, attempt: usize) -> Duration {
    let factor = 1u32.checked_shl(attempt.min(16) as u32).unwrap_or(u32::MAX);
    let exponential = base.saturating_mul(factor);
    let max_jitter_ms = (exponential / 2).as_millis().min(u64::MAX as u128) as u64;
    if max_jitter_ms == 0 {
        return exponential;
    }
    exponential.saturating_add(Duration::from_millis(
        rand::thread_rng().gen_range(0..=max_jitter_ms),
    ))
}

fn should_retry_status(status: StatusCode) -> bool {
    status.is_server_error()
        || status == StatusCode::REQUEST_TIMEOUT
        || status == StatusCode::TOO_MANY_REQUESTS
}

fn signature(secret: &str, payload: &[u8]) -> String {
    let mut mac =
        Hmac::<Sha256>::new_from_slice(secret.as_bytes()).expect("HMAC accepts any key length");
    mac.update(payload);
    format!("sha256={}", hex::encode(mac.finalize().into_bytes()))
}

#[async_trait]
impl Logger for HttpLogger {
    async fn log(&self, event: LogEvent) {
        let payload = match serde_json::to_vec(&event) {
            Ok(payload) => Bytes::from(payload),
            Err(error) => {
                error!(error = %error, event = %event.event, "webhook payload serialization failed");
                return;
            }
        };
        let prepared = PreparedEvent {
            timestamp: event.timestamp.to_rfc3339(),
            event_name: event.event.clone(),
            payload,
        };
        for worker in self
            .workers
            .iter()
            .filter(|worker| subscribes(&worker.endpoint, &prepared.event_name))
        {
            if let Err(error) = worker.tx.try_send(Message::Event(prepared.clone())) {
                warn!(
                    error = %error,
                    url = %worker.label,
                    event = %prepared.event_name,
                    "webhook endpoint queue is full or stopped; dropping event"
                );
            }
        }
    }

    async fn flush(&self) {
        let result = tokio::time::timeout(self.flush_timeout, async {
            let replies = join_all(self.workers.iter().map(|worker| async {
                let (tx, rx) = oneshot::channel();
                worker.tx.send(Message::Flush(tx)).await.ok().map(|_| rx)
            }))
            .await;
            // Workers consume messages serially, so each acknowledgement means
            // every event queued ahead of this Flush has finished delivery.
            join_all(replies.into_iter().flatten()).await;
        })
        .await;
        if result.is_err() {
            warn!(timeout_ms = %self.flush_timeout.as_millis(), "webhook flush timed out");
        }
    }

    fn name(&self) -> &'static str {
        "http"
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::logging::LogLevel;
    use axum::{body::Bytes, extract::State, http::HeaderMap, routing::post, Router};
    use std::{
        collections::VecDeque,
        sync::{Arc, Mutex},
    };
    use tokio::{sync::Semaphore, task::JoinHandle};

    #[derive(Clone)]
    struct MockState {
        requests: Arc<Mutex<Vec<CapturedRequest>>>,
        statuses: Arc<Mutex<VecDeque<StatusCode>>>,
        gate: Option<Arc<Semaphore>>,
    }

    struct CapturedRequest {
        headers: HeaderMap,
        body: Vec<u8>,
    }

    struct MockServer {
        url: String,
        requests: Arc<Mutex<Vec<CapturedRequest>>>,
        task: JoinHandle<()>,
    }

    impl MockServer {
        async fn start(statuses: Vec<StatusCode>) -> Self {
            Self::start_with_gate(statuses, None).await
        }

        async fn start_with_gate(statuses: Vec<StatusCode>, gate: Option<Arc<Semaphore>>) -> Self {
            let requests = Arc::new(Mutex::new(Vec::new()));
            let state = MockState {
                requests: requests.clone(),
                statuses: Arc::new(Mutex::new(statuses.into())),
                gate,
            };
            let app = Router::new()
                .route("/", post(capture_request))
                .with_state(state);
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
            let address = listener.local_addr().unwrap();
            let task = tokio::spawn(async move {
                axum::serve(listener, app).await.unwrap();
            });
            Self {
                url: format!("http://{address}"),
                requests,
                task,
            }
        }

        fn request_count(&self) -> usize {
            self.requests.lock().unwrap().len()
        }
    }

    impl Drop for MockServer {
        fn drop(&mut self) {
            self.task.abort();
        }
    }

    async fn capture_request(
        State(state): State<MockState>,
        headers: HeaderMap,
        body: Bytes,
    ) -> StatusCode {
        state.requests.lock().unwrap().push(CapturedRequest {
            headers,
            body: body.to_vec(),
        });
        if let Some(gate) = state.gate {
            gate.acquire().await.unwrap().forget();
        }
        state
            .statuses
            .lock()
            .unwrap()
            .pop_front()
            .unwrap_or(StatusCode::NO_CONTENT)
    }

    fn endpoint(url: &str, events: &[&str], secret: Option<&str>) -> WebhookEndpointConfig {
        WebhookEndpointConfig {
            url: url.to_string(),
            events: events.iter().map(|event| (*event).to_string()).collect(),
            secret: secret.map(str::to_string),
        }
    }

    fn config(endpoints: Vec<WebhookEndpointConfig>) -> HttpLoggerConfig {
        HttpLoggerConfig {
            endpoints,
            retry_base: Duration::ZERO,
            ..Default::default()
        }
    }

    fn event(name: &str) -> LogEvent {
        LogEvent::new(LogLevel::Info, name).field("sandbox_id", "sbx-1")
    }

    async fn wait_for_requests(server: &MockServer, expected: usize) {
        tokio::time::timeout(Duration::from_secs(2), async {
            while server.request_count() < expected {
                tokio::task::yield_now().await;
            }
        })
        .await
        .unwrap();
    }

    #[test]
    fn filters_subscriptions_and_signs_payloads() {
        let selected = endpoint("http://localhost", &["sandbox.created"], Some("secret"));
        let wildcard = endpoint("http://localhost", &[], None);
        assert!(subscribes(&selected, "sandbox.created"));
        assert!(!subscribes(&selected, "sandbox.deleted"));
        assert!(subscribes(&wildcard, "sandbox.deleted"));
        assert_eq!(
            signature("secret", b"payload"),
            "sha256=b82fcb791acec57859b989b430a826488ce2e479fdf92326bd0a2e8375a42ba4"
        );
        assert_eq!(retry_delay(Duration::ZERO, 4), Duration::ZERO);
        let delay = retry_delay(Duration::from_millis(100), 2);
        assert!((Duration::from_millis(400)..=Duration::from_millis(600)).contains(&delay));
        assert_eq!(
            endpoint_label("https://user:secret@example.com/hook?token=secret#fragment"),
            "https://example.com/hook"
        );
        assert!(should_retry_status(StatusCode::INTERNAL_SERVER_ERROR));
        assert!(should_retry_status(StatusCode::REQUEST_TIMEOUT));
        assert!(should_retry_status(StatusCode::TOO_MANY_REQUESTS));
        assert!(!should_retry_status(StatusCode::BAD_REQUEST));
    }

    #[tokio::test]
    async fn delivers_selected_event_with_exact_payload_and_signature() {
        let server = MockServer::start(vec![StatusCode::NO_CONTENT]).await;
        let logger = HttpLogger::new(config(vec![endpoint(
            &server.url,
            &["sandbox.created"],
            Some("secret"),
        )]));

        logger.log(event("sandbox.deleted")).await;
        logger.log(event("sandbox.created")).await;
        logger.flush().await;

        let requests = server.requests.lock().unwrap();
        assert_eq!(requests.len(), 1);
        let request = &requests[0];
        let payload: serde_json::Value = serde_json::from_slice(&request.body).unwrap();
        assert_eq!(payload["event"], "sandbox.created");
        assert_eq!(payload["sandbox_id"], "sbx-1");
        assert_eq!(payload["level"], "info");
        assert_eq!(
            request.headers["x-cube-event"].to_str().unwrap(),
            "sandbox.created"
        );
        assert_eq!(
            request.headers["content-type"].to_str().unwrap(),
            "application/json"
        );
        assert_eq!(
            request.headers["x-cube-signature-256"].to_str().unwrap(),
            signature("secret", &request.body)
        );
        let header_timestamp = chrono::DateTime::parse_from_rfc3339(
            request.headers["x-cube-timestamp"].to_str().unwrap(),
        )
        .unwrap();
        let payload_timestamp =
            chrono::DateTime::parse_from_rfc3339(payload["timestamp"].as_str().unwrap()).unwrap();
        assert_eq!(header_timestamp, payload_timestamp);
    }

    #[tokio::test]
    async fn delivers_to_all_matching_endpoints_and_supports_wildcard() {
        let selected = MockServer::start(vec![]).await;
        let wildcard = MockServer::start(vec![]).await;
        let logger = HttpLogger::new(config(vec![
            endpoint(&selected.url, &["sandbox.created"], None),
            endpoint(&wildcard.url, &[], None),
        ]));

        logger.log(event("sandbox.created")).await;
        logger.log(event("sandbox.deleted")).await;
        logger.flush().await;

        assert_eq!(selected.request_count(), 1);
        assert_eq!(wildcard.request_count(), 2);
        for request in wildcard.requests.lock().unwrap().iter() {
            assert!(!request.headers.contains_key("x-cube-signature-256"));
        }
    }

    #[tokio::test]
    async fn retries_transient_statuses_until_delivery_succeeds() {
        let server = MockServer::start(vec![
            StatusCode::INTERNAL_SERVER_ERROR,
            StatusCode::REQUEST_TIMEOUT,
            StatusCode::TOO_MANY_REQUESTS,
            StatusCode::NO_CONTENT,
        ])
        .await;
        let mut logger_config = config(vec![endpoint(&server.url, &[], None)]);
        logger_config.max_retries = 3;
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        logger.flush().await;

        assert_eq!(server.request_count(), 4);
    }

    #[tokio::test]
    async fn does_not_retry_permanent_client_error() {
        let server = MockServer::start(vec![StatusCode::BAD_REQUEST, StatusCode::NO_CONTENT]).await;
        let logger = HttpLogger::new(config(vec![endpoint(&server.url, &[], None)]));

        logger.log(event("sandbox.created")).await;
        logger.flush().await;

        assert_eq!(server.request_count(), 1);
    }

    #[tokio::test]
    async fn stops_after_configured_retry_limit() {
        let server = MockServer::start(vec![StatusCode::INTERNAL_SERVER_ERROR; 4]).await;
        let mut logger_config = config(vec![endpoint(&server.url, &[], None)]);
        logger_config.max_retries = 2;
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        logger.flush().await;

        assert_eq!(server.request_count(), 3);
    }

    #[tokio::test]
    async fn retries_timed_out_requests() {
        let gate = Arc::new(Semaphore::new(0));
        let server = MockServer::start_with_gate(vec![], Some(gate)).await;
        let mut logger_config = config(vec![endpoint(&server.url, &[], None)]);
        logger_config.max_retries = 1;
        logger_config.timeout = Duration::from_millis(100);
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        logger.flush().await;

        assert_eq!(server.request_count(), 2);
    }

    #[tokio::test]
    async fn retries_transport_errors_until_exhausted() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let url = format!("http://{}", listener.local_addr().unwrap());
        drop(listener);

        let endpoint = endpoint(&url, &[], None);
        let event = event("sandbox.created");
        let payload = Bytes::from(serde_json::to_vec(&event).unwrap());
        let prepared = PreparedEvent {
            timestamp: event.timestamp.to_rfc3339(),
            event_name: event.event,
            payload,
        };
        let attempts = deliver_to_endpoint(
            &reqwest::Client::new(),
            DeliveryConfig {
                max_retries: 2,
                retry_base: Duration::ZERO,
                max_duration: MAX_DELIVERY_DURATION,
            },
            &endpoint,
            &endpoint_label(&endpoint.url),
            &prepared,
        )
        .await;

        assert_eq!(attempts, 3);
    }

    #[tokio::test]
    async fn caps_total_delivery_duration() {
        let gate = Arc::new(Semaphore::new(0));
        let server = MockServer::start_with_gate(vec![], Some(gate)).await;
        let endpoint = endpoint(&server.url, &[], None);
        let event = event("sandbox.created");
        let payload = Bytes::from(serde_json::to_vec(&event).unwrap());
        let prepared = PreparedEvent {
            timestamp: event.timestamp.to_rfc3339(),
            event_name: event.event,
            payload,
        };

        let attempts = deliver_to_endpoint(
            &reqwest::Client::new(),
            DeliveryConfig {
                max_retries: usize::MAX,
                retry_base: Duration::ZERO,
                max_duration: Duration::from_millis(20),
            },
            &endpoint,
            &endpoint_label(&endpoint.url),
            &prepared,
        )
        .await;

        assert_eq!(attempts, 1);
    }

    #[tokio::test]
    async fn flush_returns_after_configured_timeout() {
        let gate = Arc::new(Semaphore::new(0));
        let server = MockServer::start_with_gate(vec![], Some(gate.clone())).await;
        let mut logger_config = config(vec![endpoint(&server.url, &[], None)]);
        logger_config.flush_timeout = Duration::from_millis(20);
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        wait_for_requests(&server, 1).await;
        tokio::time::timeout(Duration::from_millis(200), logger.flush())
            .await
            .unwrap();
        gate.add_permits(1);
    }

    #[tokio::test]
    async fn drops_event_without_blocking_when_queue_is_full() {
        let gate = Arc::new(Semaphore::new(0));
        let server = MockServer::start_with_gate(vec![], Some(gate.clone())).await;
        let mut logger_config = config(vec![endpoint(&server.url, &[], None)]);
        logger_config.queue_capacity = 1;
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        wait_for_requests(&server, 1).await;
        logger.log(event("sandbox.paused")).await;
        tokio::time::timeout(
            Duration::from_millis(100),
            logger.log(event("sandbox.resumed")),
        )
        .await
        .unwrap();

        gate.add_permits(2);
        logger.flush().await;
        assert_eq!(server.request_count(), 2);
    }

    #[tokio::test]
    async fn slow_endpoint_does_not_block_other_endpoints() {
        let gate = Arc::new(Semaphore::new(0));
        let slow = MockServer::start_with_gate(vec![], Some(gate.clone())).await;
        let healthy = MockServer::start(vec![]).await;
        let mut logger_config = config(vec![
            endpoint(&slow.url, &[], None),
            endpoint(&healthy.url, &[], None),
        ]);
        logger_config.max_retries = 0;
        let logger = HttpLogger::new(logger_config);

        logger.log(event("sandbox.created")).await;
        wait_for_requests(&slow, 1).await;
        wait_for_requests(&healthy, 1).await;

        logger.log(event("sandbox.paused")).await;
        wait_for_requests(&healthy, 2).await;
        assert_eq!(slow.request_count(), 1);

        gate.add_permits(2);
        logger.flush().await;
        assert_eq!(slow.request_count(), 2);
    }
}
