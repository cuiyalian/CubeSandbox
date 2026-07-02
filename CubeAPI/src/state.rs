// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use crate::cubemaster::CubeMasterClient;
use crate::db::AgentHubStore;
use crate::logging::ArcLogger;
use crate::services::AppServices;
use chrono::{DateTime, Utc};
use dashmap::DashMap;
use governor::{DefaultKeyedRateLimiter, Quota, RateLimiter};
use std::num::NonZeroU32;
use std::sync::Arc;
use std::time::Duration;

const TERMINAL_TICKET_PRUNE_INTERVAL: Duration = Duration::from_secs(30);

#[derive(Clone, Debug)]
pub struct TerminalTicket {
    pub sandbox_id: String,
    pub container_id: Option<String>,
    pub session_id: String,
    pub request_id: String,
    pub operator: String,
    pub expires_at: DateTime<Utc>,
}

/// Shared application state passed to every handler via Axum's `State` extractor.
/// All fields must be cheap to clone (Arc / DashMap / etc.) — Axum clones State
/// on every request, so real data must live behind Arc.
#[derive(Clone)]
pub struct AppState {
    /// Per-API-key rate limiter (token bucket).
    pub rate_limiter: Arc<DefaultKeyedRateLimiter<String>>,

    /// Shared reqwest connection pool.
    pub http_client: reqwest::Client,

    /// Shared business services built on top of CubeMaster.
    pub services: AppServices,

    /// Structured event logger (fan-out to all configured backends).
    pub logger: ArcLogger,

    /// Server config snapshot.
    pub config: Arc<crate::config::ServerConfig>,

    /// Optional database-backed AgentHub instance store.
    pub agenthub_store: Option<AgentHubStore>,

    /// Short-lived, one-time Web Terminal tickets. Tickets authorize WebSocket
    /// upgrade without exposing API keys or WebUI session tokens in the URL.
    pub terminal_tickets: Arc<DashMap<String, TerminalTicket>>,
}

impl AppState {
    /// Construct AppState with all backends initialised.
    ///
    /// The `logger` is built externally (in `main.rs`) because `FileLogger::new`
    /// is async and requires the Tokio runtime to be running.
    pub async fn new(config: crate::config::ServerConfig, logger: ArcLogger) -> Self {
        let quota = Quota::per_second(NonZeroU32::new(config.rate_limit_per_sec.max(1)).unwrap());
        let rate_limiter = Arc::new(RateLimiter::keyed(quota));

        let http_client = reqwest::Client::builder()
            .pool_max_idle_per_host(100)
            .connection_verbose(false)
            .build()
            .expect("failed to build HTTP client");

        let cubemaster = CubeMasterClient::new(config.cubemaster_url.clone(), http_client.clone());
        let services = AppServices::new(&config, cubemaster.clone());
        let agenthub_store = match config
            .database_url
            .as_deref()
            .filter(|v| !v.trim().is_empty())
        {
            Some(url) => match AgentHubStore::connect(url).await {
                Ok(store) => Some(store),
                Err(err) => {
                    tracing::warn!(error = %err, "agenthub database disabled");
                    None
                }
            },
            None => None,
        };

        let terminal_tickets = Arc::new(DashMap::new());
        spawn_terminal_ticket_pruner(terminal_tickets.clone(), TERMINAL_TICKET_PRUNE_INTERVAL);

        Self {
            rate_limiter,
            http_client,
            services,
            logger,
            config: Arc::new(config),
            agenthub_store,
            terminal_tickets,
        }
    }
}

pub(crate) fn prune_expired_terminal_tickets(
    tickets: &DashMap<String, TerminalTicket>,
    now: DateTime<Utc>,
) {
    tickets.retain(|_, ticket| ticket.expires_at > now);
}

fn spawn_terminal_ticket_pruner(
    tickets: Arc<DashMap<String, TerminalTicket>>,
    interval_duration: Duration,
) {
    tokio::spawn(async move {
        let mut interval = tokio::time::interval(interval_duration);
        loop {
            interval.tick().await;
            prune_expired_terminal_tickets(tickets.as_ref(), Utc::now());
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;
    use chrono::Duration as ChronoDuration;

    fn ticket(expires_at: DateTime<Utc>) -> TerminalTicket {
        TerminalTicket {
            sandbox_id: "sandbox-1".to_string(),
            container_id: Some("container-1".to_string()),
            session_id: "session-1".to_string(),
            request_id: "request-1".to_string(),
            operator: "operator-1".to_string(),
            expires_at,
        }
    }

    #[test]
    fn prune_expired_terminal_tickets_removes_only_expired_entries() {
        let tickets = DashMap::new();
        let now = Utc::now();
        tickets.insert(
            "expired".to_string(),
            ticket(now - ChronoDuration::seconds(1)),
        );
        tickets.insert(
            "valid".to_string(),
            ticket(now + ChronoDuration::seconds(60)),
        );

        prune_expired_terminal_tickets(&tickets, now);

        assert!(!tickets.contains_key("expired"));
        assert!(tickets.contains_key("valid"));
    }

    #[tokio::test]
    async fn terminal_ticket_pruner_removes_expired_entries_periodically() {
        let tickets = Arc::new(DashMap::new());
        let now = Utc::now();
        tickets.insert(
            "expired".to_string(),
            ticket(now - ChronoDuration::seconds(1)),
        );
        tickets.insert(
            "valid".to_string(),
            ticket(now + ChronoDuration::seconds(60)),
        );

        spawn_terminal_ticket_pruner(tickets.clone(), Duration::from_millis(5));

        tokio::time::timeout(Duration::from_secs(1), async {
            while tickets.contains_key("expired") {
                tokio::time::sleep(Duration::from_millis(5)).await;
            }
        })
        .await
        .expect("expired terminal ticket should be pruned");

        assert!(!tickets.contains_key("expired"));
        assert!(tickets.contains_key("valid"));
    }
}
