# Shared product turns

FastClaw hosts a Redis-backed job API and a single TypeScript client in
`sdk/turns.ts`. Product builds vendor this file at `src/server/turns.ts`
to keep their repositories independently buildable. Copy it together with
protocol changes and compare the files before release.

## Rollout

1. Configure the gateway with its existing Redis settings. Use a private
   Redis instance with sufficient memory, persistence and no eviction of
   live keys. Setting `FASTCLAW_REDIS_ADDR` also enables the gateway's
   Redis message bus and channel leases. Check those before enabling Redis
   on a previously single-node gateway. Use distinct `FASTCLAW_REDIS_PREFIX`
   values for staging and production.
2. Set `FASTCLAW_TURN_APPS` in the gateway secret manager. Its value is a
   JSON object keyed by product name. Each entry contains an `origin`
   (HTTPS only, no trailing slash, credentials or path) and a unique
   `secret` (generate at least 32 random bytes and encode as hex).
   Use a separate entry per product and environment. Omit the variable
   to disable registration of the API. A configured broker requires Redis.
3. Deploy the gateway, then the product's callback code before enabling
   submissions. Give each product its own `FASTCLAW_TURN_APP` matching
   the entry name and `FASTCLAW_TURN_SECRET` matching its secret.
   `FASTCLAW_TURN_URL` is the gateway's HTTPS origin. Keep the existing
   FastClaw API keys and billing secrets separate. Set all three turn
   variables together. An incomplete configuration fails closed.
4. Permit gateway POSTs to the exact product path
   `/api/fastclaw/turn`. Preserve streaming and disable response caching
   and proxy buffering. Stage with separate secrets, DB and callback origin.
   Keep the callback reachable through the entire drain period.
5. Check a browser disconnect followed by reattachment, explicit stop,
   duplicate webhook, IM photo followed by caption, mixed-device group,
   and one billing entry per completed turn. For rollback, drain accepted
   jobs before clearing all three product variables. Keep the previous
   backend available until verification is complete.

## Execution

All broker requests carry the service-only headers `X-Turn-App` and
`Authorization: Bearer <product secret>`. Only trusted product backends
may call this API. Authorization of the end user, the session and device
ownership remains with the product. Never send browser cookies or desktop
bearer tokens in job payloads.

| Endpoint | Operation |
| --- | --- |
| POST /v1/turns | Submit `{kind,user,session,nonce,payload}`. The same user/session/nonce returns the original id. A second live nonce gets 409. |
| GET /v1/turns?user=…&session=… | Lookup the active run. Omit session to list active sessions. |
| GET /v1/turns/{id} | Read state and the latest snapshot. Use `?control=1` for lightweight stop polling. |
| POST /v1/turns/{id}/claim | Atomically take the payload once. Replays return 409. |
| POST /v1/turns/{id}/snapshot | Replace the latest live progress, up to 2 MiB. |
| GET /v1/turns/{id}/stream | Follow the original product response or replay from a byte `offset`. Resume on a complete SSE frame boundary. |
| DELETE /v1/turns/{id} | Request cancellation. Chat runners poll the flag. Clawbot uses its DB stop mechanism. |
| POST /v1/turns/batch | Coalesce IM messages for a product/account/user/session after 2.5 seconds of quiet, up to 6 seconds per burst. |

The gateway signs the exact JSON bytes of `{id,phase,time}` with HMAC-SHA256
in the hex `X-Turn-Signature` header. The product checks a 120-second
timestamp window. In the execute phase it claims the job, runs its normal
business handler and streams to FastClaw. This independent HTTP request owns
the original FastClaw completion call, message persistence and billing.
A browser only subscribes to the replay stream. The terminal notification
(completed, cancelled or failed) acknowledges the execution outcome. It
must never apply the charge again. A completed transport may still contain
a product-level error.

A job allows 8 MiB input, 30 minutes of execution and 16 MiB of replay.
After the replay limit the gateway drains the producer for settlement and
reports a failed stream. Redis retains status and idempotency for one hour
from submission and output for an hour from the last write. Treat Redis
contents as private message data. Unclaimed dispatches can retry up to five
times. A lost claimed run is marked failed after lease expiry. There is
no automatic replay of side effects or checkpoint restart. Review failures
before resubmission. Terminal notification delivery gets three attempts.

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
