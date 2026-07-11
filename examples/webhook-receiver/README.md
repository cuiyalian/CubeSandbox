# CubeSandbox Webhook receiver

This dependency-free Python receiver prints every verified CubeSandbox lifecycle event as JSON.

```bash
export CUBE_WEBHOOK_SECRET='replace-with-a-random-shared-secret'
python3 receiver.py
```

Configure CubeAPI with the same value:

```bash
export CUBE_API_WEBHOOK_ENDPOINTS='[{"url":"http://127.0.0.1:9010/webhooks/cube","events":["sandbox.created","sandbox.deleted","sandbox.paused","sandbox.resumed"],"secret":"replace-with-a-random-shared-secret"}]'
```

Restart CubeAPI, then create, pause, resume, or delete a sandbox. The receiver prints a payload similar to:

```json
{
  "timestamp": "2026-07-11T08:15:30Z",
  "level": "info",
  "event": "sandbox.created",
  "sandbox_id": "sbx-123",
  "template_id": "tpl-456"
}
```

`X-Cube-Signature-256` is `sha256=` followed by the lowercase hex HMAC-SHA256 of the raw request body. For a WeCom bot or generic alerting gateway, use its incoming Webhook URL as `url`; leave `secret` out when that receiver does not support this verification header.
