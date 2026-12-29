# Pull-based FastClaw turns

The FastClaw gateway runs chat and AGC completions independently of HTTP
readers. It never calls a site to execute or settle a turn. The site pulls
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
3. Deploy each product's Worker together with the `TURN_RUNNER` Workflow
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
