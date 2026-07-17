# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0

from __future__ import annotations

import os
from dataclasses import dataclass, field


@dataclass
class Config:
    """SDK configuration. All fields can be set via environment variables."""

    api_url: str = field(
        default_factory=lambda: os.environ.get("CUBE_API_URL", "http://127.0.0.1:3000")
    )
    api_key: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_API_KEY")
        or os.environ.get("E2B_API_KEY")
    )
    template_id: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_TEMPLATE_ID")
    )
    proxy_node_ip: str | None = field(
        default_factory=lambda: os.environ.get("CUBE_PROXY_NODE_IP")
    )
    proxy_port: int = field(
        default_factory=lambda: int(os.environ.get("CUBE_PROXY_PORT_HTTP", "80"))
    )
    sandbox_domain: str = field(
        default_factory=lambda: os.environ.get("CUBE_SANDBOX_DOMAIN", "cube.app")
    )
    timeout: int = 300
    request_timeout: float = 30.0

    def __post_init__(self) -> None:
        self.api_url = self.api_url.rstrip("/")


def _auth_headers(cfg: "Config") -> dict[str, str]:
    """Return the ``X-API-Key`` header when an API key is configured.

    CubeAPI only enforces auth when it is started with an auth-callback URL;
    in the default deployment no callback is set and every request passes
    through unauthenticated. So the key is optional here: when
    ``CUBE_API_KEY`` / ``E2B_API_KEY`` / ``Config.api_key`` is unset we send no
    auth header and behavior is unchanged; when set we attach
    ``X-API-Key: <key>`` so the SDK also works against an auth-enabled backend.

    This is the single source of truth shared by the control plane
    (``sandbox``/``template`` REST calls) and the data plane (envd requests
    routed through CubeProxy -> CubeAPI's auth middleware).
    """
    if cfg.api_key:
        return {"X-API-Key": cfg.api_key}
    return {}