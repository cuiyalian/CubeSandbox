// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

//! Asynchronous outbound Webhook backend for selected structured events.

use super::{LogEvent, Logger};
use async_trait::async_trait;
use hmac::{Hmac, Mac};
use reqwest::StatusCode;
use sha2::Sha256;
use std::time::Duration;
use tokio::sync::{mpsc, oneshot};
use tracing::{error, warn};

use crate::config::WebhookEndpointConfig;

#[derive(Debug, Clone)]
pub struct HttpLoggerConfig {
    pub endpoints: Vec<WebhookEndpointConfig>,
    pub max_retries: usize,
    pub timeout: Duration,
    pub retry_base: Duration,
    pub queue_capacity: usize,
}

impl Default for HttpLoggerConfig {
    fn default() -> Self {
        Self {
            endpoints: Vec::new(),
            max_retries: 3,
            timeout: Duration::from_secs(5),
            retry_base: Duration::from_millis(250),
            queue_capacity: 1024,
        }
    }
}

#[derive(Clone)]
pub struct HttpLogger {
    tx: mpsc::Sender<Message>,
}

enum Message {
    Event(LogEvent),
    Flush(oneshot::Sender<()>),
}

impl HttpLogger {
    pub fn new(config: HttpLoggerConfig) -> Self {
        let (tx, mut rx) = mpsc::channel(config.queue_capacity.max(1));
        let client = reqwest::Client::builder()
            .timeout(config.timeout)
            .build()
            .expect("webhook HTTP client configuration is valid");
        tokio::spawn(async move {
            while let Some(message) = rx.recv().await {
                match message {
                    Message::Event(event) => deliver_event(&client, &config, event).await,
                    Message::Flush(reply) => {
                        let _ = reply.send(());
                    }
                }
            }
        });
        Self { tx }
    }
}

async fn deliver_event(client: &reqwest::Client, config: &HttpLoggerConfig, event: LogEvent) {
    let payload = match serde_json::to_vec(&event) {
        Ok(payload) => payload,
        Err(error) => {
            error!(error = %error, event = %event.event, "webhook payload serialization failed");
            return;
        }
    };
    for endpoint in config.endpoints.iter().filter(|endpoint| subscribes(endpoint, &event.event)) {
        deliver_to_endpoint(client, config, endpoint, &event, &payload).await;
    }
}

fn subscribes(endpoint: &WebhookEndpointConfig, event: &str) -> bool {
    endpoint.events.is_empty() || endpoint.events.iter().any(|item| item == event)
}

async fn deliver_to_endpoint(
    client: &reqwest::Client,
    config: &HttpLoggerConfig,
    endpoint: &WebhookEndpointConfig,
    event: &LogEvent,
    payload: &[u8],
) {
    for attempt in 0..=config.max_retries {
        let mut request = client
            .post(endpoint.url.as_str())
            .header("content-type", "application/json")
            .header("x-cube-event", event.event.as_str())
            .header("x-cube-timestamp", event.timestamp.to_rfc3339())
            .body(payload.to_vec());
        if let Some(secret) = endpoint.secret.as_deref().filter(|secret| !secret.is_empty()) {
            request = request.header("x-cube-signature-256", signature(secret, payload));
        }
        match request.send().await {
            Ok(response) if response.status().is_success() => return,
            Ok(response) if !should_retry_status(response.status()) => {
                warn!(url = %endpoint.url, status = %response.status(), event = %event.event, "webhook delivery rejected without retry");
                return;
            }
            Ok(response) => warn!(url = %endpoint.url, status = %response.status(), event = %event.event, attempt, "webhook delivery failed"),
            Err(error) => warn!(url = %endpoint.url, error = %error, event = %event.event, attempt, "webhook delivery request failed"),
        }
        if attempt < config.max_retries {
            let factor = 1u32.checked_shl(attempt.min(16) as u32).unwrap_or(u32::MAX);
            tokio::time::sleep(config.retry_base.saturating_mul(factor)).await;
        }
    }
    error!(url = %endpoint.url, event = %event.event, "webhook delivery exhausted retries");
}

fn should_retry_status(status: StatusCode) -> bool {
    status.is_server_error() || status == StatusCode::REQUEST_TIMEOUT || status == StatusCode::TOO_MANY_REQUESTS
}

fn signature(secret: &str, payload: &[u8]) -> String {
    let mut mac = Hmac::<Sha256>::new_from_slice(secret.as_bytes()).expect("HMAC accepts any key length");
    mac.update(payload);
    format!("sha256={}", hex::encode(mac.finalize().into_bytes()))
}

#[async_trait]
impl Logger for HttpLogger {
    async fn log(&self, event: LogEvent) {
        if let Err(error) = self.tx.try_send(Message::Event(event)) {
            warn!(error = %error, "webhook queue is full or stopped; dropping event");
        }
    }

    async fn flush(&self) {
        let (tx, rx) = oneshot::channel();
        if self.tx.send(Message::Flush(tx)).await.is_ok() {
            let _ = rx.await;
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
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    #[test]
    fn filters_subscriptions_and_signs_payloads() {
        let endpoint = WebhookEndpointConfig {
            url: "http://localhost".to_string(),
            events: vec!["sandbox.created".to_string()],
            secret: Some("secret".to_string()),
        };
        assert!(subscribes(&endpoint, "sandbox.created"));
        assert!(!subscribes(&endpoint, "sandbox.deleted"));
        assert_eq!(
            signature("secret", b"payload"),
            "sha256=b82fcb791acec57859b989b430a826488ce2e479fdf92326bd0a2e8375a42ba4"
        );
    }

    #[tokio::test]
    async fn delivers_selected_event_with_signature() {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let (request_tx, request_rx) = oneshot::channel();
        tokio::spawn(async move {
            let (mut stream, _) = listener.accept().await.unwrap();
            let mut request = vec![0; 4096];
            let size = stream.read(&mut request).await.unwrap();
            request.truncate(size);
            request_tx.send(String::from_utf8(request).unwrap()).unwrap();
            stream.write_all(b"HTTP/1.1 204 No Content\r\ncontent-length: 0\r\n\r\n").await.unwrap();
        });
        let logger = HttpLogger::new(HttpLoggerConfig {
            endpoints: vec![WebhookEndpointConfig {
                url: format!("http://{address}"),
                events: vec!["sandbox.created".to_string()],
                secret: Some("secret".to_string()),
            }],
            ..Default::default()
        });
        logger
            .log(LogEvent::new(LogLevel::Info, "sandbox.created").field("sandbox_id", "sbx-1"))
            .await;
        let request = tokio::time::timeout(Duration::from_secs(2), request_rx)
            .await
            .unwrap()
            .unwrap();
        assert!(request.contains("x-cube-event: sandbox.created"));
        assert!(request.contains("x-cube-signature-256: sha256="));
        assert!(request.contains("sandbox_id"));
    }
}
