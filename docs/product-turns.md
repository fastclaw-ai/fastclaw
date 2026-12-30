# FastClaw asynchronous turns

The FastClaw gateway runs chat and AGC completions independently of HTTP
readers. A native turn may notify an HTTPS endpoint when its result is
ready. Only the task ID travels in this notification. The site pulls
the native stream, interprets its tools, saves the answer, sends any IM
messages and applies its own billing policy. Existing billing authorization
hooks, Trig and IM webhooks have separate purposes and remain unchanged.

## Rollout

1. Deploy this FastClaw version with private Redis, persistence, enough
   memory and no eviction of live keys. Use a distinct
   `FASTCLAW_REDIS_PREFIX` per environment. Setting `FASTCLAW_REDIS_ADDR`
   also enables the gateway message bus and channel leases. Verify both
   before moving traffic. Authenticated turn requests return 503 when
   the broker is absent. Drain any previous preview jobs before upgrading.
2. Use the site's existing HTTPS gateway origin and User API key. The key
   owner and key ID isolate job data. Rotating a token in place preserves
   access, replacing the key with a new ID does not. Use separate accounts
   for independent agents, billing and machine ownership. Keep staging and
   production keys separate. Restrict keys to trusted servers.
3. For products using `/v1/turn-runs`, deploy the Worker with the `TURN_RUNNER` Workflow
   binding and minute Cron Trigger in its Wrangler template. Pick a unique
   workflow name for each deployment. Retain other triggers, Hyperdrive
   and existing secrets. The site checks its queued envelopes locally
   using the existing `AUTH_SECRET`. No signing key or callback origin
   needs registration at the gateway. The normal Node path is used when
   the Workflow binding is absent.
4. Verify disconnect, reattachment, stop, duplicate submissions, a mixed
   group, Trig delivery, IM batching and a single settlement. Drain live
   runs before changing site credentials or rolling back a Worker. Allow
   current FastClaw requests to finish before shutting the gateway down.

## Native API

Use `Authorization: Bearer <User API key>`. The submitter must verify
end-user and conversation ownership. Never include cookies or bearer
tokens in a payload. These endpoints require the server's User key,
without a separate end-user header. Send the end user in the job.

```json
{
  "kind": "chat",
  "user": "user-123",
  "session": "conversation-123",
  "sessionKey": "conversation-123",
  "nonce": "message-123",
  "payload": {
    "agent_id": "agent-123",
    "stream": true,
    "messages": [{"role":"user","content":"Hello"}]
  }
}
```

| Endpoint | Behavior |
| --- | --- |
| POST /v1/turns | Returns id and created. Use kind chat or group with the matching original completion body. The sessionKey, agent and channel fields carry the supported header values. |
| GET /v1/turns?user=…&session=… | Find the active turn. Omit session to list active session IDs. |
| GET /v1/turns/{id} | Read state, result_path, user, session, kind and Unix deadline. |
| GET /v1/turns/{id}/stream?offset=0 | Replay from a byte offset and follow live output. Retain any partial frame when resuming. |
| GET /v1/turns/{id}/result | Returns 202 while running, then the captured HTTP status and body including the original SSE usage and file events. |
| DELETE /v1/turns/{id} | Request cancellation. Closing a subscriber has no effect on execution. |

The same user, session and nonce return the original ID. Another live nonce
on that session returns 409. A transport success can still include an agent
error event. Interpret the same protocol as the synchronous endpoint.

## Optional completion notifications

Upgrade all gateway replicas before enabling notifications. Older servers
ignore unknown fields. Only `POST /v1/turns` accepts a top-level
`notify_url`. Omit it to keep stream or polling behavior unchanged.
The product chooses the endpoint from its own trusted configuration for
each task. No registration or new secret is required.

```json
{
  "kind": "chat",
  "user": "user-123",
  "session": "conversation-123",
  "nonce": "imc-message-id",
  "notify_url": "https://app.example.com/api/fastclaw/notify",
  "payload": {
    "agent_id": "agent-123",
    "stream": true,
    "messages": [{"role": "user", "content": "Hello"}]
  }
}
```

The same field works with `kind: "group"`. FastClaw accepts public HTTPS
URLs on port 443 up to 2048 bytes, without credentials or a fragment.
Keep tokens and personal data out of the URL. The gateway checks DNS on
submission and again when dialing. Redirects are never followed. The
first accepted nonce fixes the destination, even if the caller resubmits
with another URL.

When the state becomes `completed`, `failed` or `cancelled`, FastClaw
POSTs JSON such as `{"task_id":"EXAMPLE123"}`. The ID equals the submission
response's `id`. The response content, usage, session and API key stay
out of the notification. The callback may arrive before the submitter
has saved the ID. Return a retryable error until that mapping is ready.

### Receiving a notification

Use the server-only helpers in [turn-notify.ts](../sdk/turn-notify.ts).

1. Submit with `submitNotifiedTurn(credentials, job)`. Keep the original nonce
   for retries. Store the task ID with the business record, user and session.
2. Limit the POST body to 512 bytes. Pass its exact text, the
   `X-Fastclaw-Signature` header and the submitting API key to
   `verifyTurnNotification`. Reject a null result. Accept only known IDs.
3. Call `readNotifiedTurn(credentials, id)` against the configured FastClaw
   origin. Compare the user and session to the stored record. A completed
   turn returns the original HTTP response including SSE if requested.
   Parse usage and tool errors according to the original protocol.
   Never send partial output from cancelled or failed turns as a success.
4. Deduplicate by task ID in durable storage. Commit any charge and the
   pending IM delivery together, then dispatch through the site's own IMC
   client. Return 2xx once the work is durably accepted. Duplicate deliveries
   should also return 2xx. Keep exactly one owner for settlement. Do not
   charge again from an existing Workflow or usage synchronizer.

The header uses `t=<unix seconds>,v1=<lowercase hex>`. Derive the binary
per-task secret with HMAC-SHA256 keyed by the submitting API key over UTF-8
`fastclaw.turn.notify.v1`, a single zero byte and the task ID. Sign the
timestamp, a literal dot and the original body with that secret using
HMAC-SHA256. Verify in constant time within five minutes. Redis stores
only the scoped signing secret for delivery. Drain outstanding tasks
before rotating credentials.

### Delivery and recovery

The Redis queue survives gateway restarts. An expired lease can result in
duplicate delivery. Each attempt has a ten-second timeout. Non-2xx or
transport failures retry after 5 seconds, 30 seconds, 2 minutes, 5 minutes
and 10 minutes. Retries send only the notification. If the executing
process disappears, the deadline triggers a failure notification.

`GET /v1/turns/{id}` includes `notify_state` for opted-in tasks. Its values
are `pending`, `delivered` and `failed`. Reconcile undelivered results before
the one-hour retention window ends. Delivery failure leaves the turn result
intact. A notification covers one native completion. Product jobs with
several native turns still need their own orchestration.

## Site orchestration

One site run can involve multiple native turns, local tools or devices.
The SDK reserves a run in `/v1/turn-runs` before acknowledging a webhook or
opening browser SSE. The Workflow receives only the ID and atomically
claims the site envelope. Normal product code runs inside the Workflow.
The completion adapter submits each native request with a stable retry
nonce, follows its FastClaw stream and resumes by byte offset on transport
errors. Browser reconnection reads the separately buffered product stream
or snapshot. Output appends check the expected byte offset. Cancelling
a run also stops native turns linked to it.

The minute cron queries `/v1/turn-runs/pending` for missed starts. Only a
single claim succeeds, including across competing isolates. A separate
Workflow step retries final acknowledgement without replaying product
side effects. A browser disconnect does not stop the Workflow. A hard
crash after claim, or loss of an executing gateway, can still interrupt
a job. Do not blindly replay tools, IM sends or charges. Inspect the
product records and native results before reconciling a failed run.

Inputs are limited to 8 MiB including the envelope, snapshots to 2 MiB
and each replay to 16 MiB. Runs have a 30-minute deadline. Redis retains
status and idempotency for one hour from submission and stream data for
one hour from the last append. Treat Redis as private message storage.

Keep `sdk/turns.ts` and `sdk/turn-fetch.ts` synchronized with the copies in
each site's `src/server/`. Copy `sdk/turn-workflow.ts` to its project root.
The credential adapter and product handlers remain site-specific.

## Devices

Products use FastClaw Machines with a separate FastClaw account per product
and the owner's `X-Fastclaw-End-User`. Only enable
`FASTCLAW_MACHINE_LINK_ACCOUNTS` for explicitly trusted account IDs
(comma-separated) that require the extra session and workspace RPCs.
This grants access to agent prompts, approvals and file reads for linked
devices. Dashboard sessions and agent-scoped keys cannot use the link API.
Set `FASTCLAW_PUBLIC_URL` to the public gateway origin.

Douchat opts into new pairings with `FASTCLAW_AGL_HUB=true`. Existing
HTTP devices remain on the old path. New devices dial FastClaw directly
and appear as local machine references. `POST /v1/machines/{id}/link`
accepts a permitted method and params, or method `events` with a session,
after cursor and wait in milliseconds. Live WebSocket links and their
bounded replay windows (4096 events or 8 MiB per link) belong to a single
gateway process. Route the product's machine API and daemon connections to
the same gateway. Redis job coordination does not move WebSockets between
replicas. Reconnects can lose buffered device events.
