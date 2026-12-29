// Shared server-only client. Source: fastclaw/sdk/turns.ts
import { createHmac, timingSafeEqual } from 'node:crypto';

import { getTurnCredentials } from './turn-credentials';
import { withinTurn } from './turn-fetch';

export interface TurnJob {
  kind: string;
  user: string;
  session: string;
  nonce: string;
  payload: unknown;
}
export interface TurnInfo {
  id: string;
  kind: string;
  state: string;
  snapshot?: string;
  cancel?: string;
}

interface Runner {
  create(input: { id: string; params: { id: string } }): Promise<unknown>;
}
function runner() {
  return (
    globalThis as typeof globalThis & { __CF_ENV__?: { TURN_RUNNER?: Runner } }
  ).__CF_ENV__?.TURN_RUNNER;
}
export const sharedTurns = () => Boolean(runner());

async function call(
  path: string,
  method = 'GET',
  value?: unknown,
  stream = false
) {
  if (!sharedTurns()) throw new Error('FastClaw turns disabled');
  const { baseUrl, apiKey } = await getTurnCredentials();
  const url = baseUrl.trim().replace(/\/+$/, '');
  if (
    !apiKey.trim() ||
    !url ||
    new URL(url).protocol !== 'https:' ||
    new URL(url).origin !== url
  )
    throw new Error(
      'FastClaw turns require an HTTPS origin and a user API key'
    );
  const binary = value instanceof Uint8Array;
  const res = await fetch(url + '/v1/turn-runs' + path, {
    method,
    redirect: 'manual',
    headers: {
      Authorization: 'Bearer ' + apiKey.trim(),
      'Content-Type': binary ? 'application/octet-stream' : 'application/json',
    },
    body: binary
      ? (value as BodyInit)
      : value === undefined
        ? undefined
        : JSON.stringify(value),
    ...(stream
      ? {}
      : { signal: AbortSignal.timeout(path === '/batch' ? 10000 : 7000) }),
  });
  if (stream) return res;
  if (!res.ok) {
    await res.body?.cancel();
    throw Object.assign(
      new Error('FastClaw turn request failed (' + res.status + ')'),
      { status: res.status }
    );
  }
  return res;
}

export async function currentTurn(
  user: string,
  session: string
): Promise<TurnInfo | null> {
  return (await call('?' + new URLSearchParams({ user, session }))).json();
}

export async function activeSessions(user: string): Promise<string[]> {
  return (await call('?' + new URLSearchParams({ user }))).json();
}
export async function cancelSharedTurn(user: string, session: string) {
  const turn = await currentTurn(user, session);
  if (!turn) return false;
  await (await call('/' + turn.id, 'DELETE')).json();
  return true;
}
// A gateway credential alone must never authorize a forged product session.
// Authenticate the local envelope with the existing site auth secret. This
// tag stays inside the queued data and is never used for API authentication.
function tag(data: string) {
  const secret = process.env.AUTH_SECRET;
  if (!secret) throw new Error('Missing site AUTH_SECRET');
  return createHmac('sha256', secret)
    .update('product-turn-v1\0')
    .update(data)
    .digest('hex');
}

function schedule(id: string, recover = false) {
  if (typeof id !== 'string' || !/^[a-zA-Z0-9_-]{1,64}$/.test(id))
    throw new Error('Invalid FastClaw job ID');
  return runner()!.create({
    id: recover ? id + '-' + Math.floor(Date.now() / 60000) : id,
    params: { id },
  });
}

export async function recoverTurns() {
  if (!sharedTurns()) return;
  const ids = (await (await call('/pending')).json()) as string[];
  for (let i = 0; i < ids.length; i += 5)
    await Promise.all(ids.slice(i, i + 5).map((id) => schedule(id, true)));
}

export async function submitTurn(job: TurnJob) {
  const data = JSON.stringify({ job, issued: Date.now() });
  const { id, created } = (await (
    await call('', 'POST', { ...job, payload: { data, tag: tag(data) } })
  ).json()) as { id: string; created: boolean };
  if (typeof id !== 'string' || !/^[a-zA-Z0-9_-]{1,64}$/.test(id))
    throw new Error('Invalid FastClaw job ID');
  if (created) {
    // The Redis reservation is durable. A scheduled scan covers the gap
    // between accepting it and starting the Workflow.
    try {
      await schedule(id);
    } catch {
      console.warn('[turn] queued for cron recovery', id);
    }
  }
  return id;
}
export async function relayTurn(id: string, offset = 0) {
  const res = await call(
    '/' + id + '/stream?offset=' + offset,
    'GET',
    undefined,
    true
  );
  return new Response(res.body, {
    status: res.status,
    headers: {
      'Cache-Control': 'no-store',
      'Content-Type': res.headers.get('content-type') || 'application/json',
      'X-Accel-Buffering': 'no',
    },
  });
}
export async function launchStream(job: TurnJob) {
  try {
    return await relayTurn(await submitTurn(job));
  } catch (err) {
    if ((err as { status?: number }).status === 409)
      return Response.json(
        {
          code: 'run_in_progress',
          message: 'This conversation is still replying.',
        },
        { status: 409 }
      );
    throw err;
  }
}

// For IM and scheduled jobs, await the existing business handler inside
// the Workflow step. Its execution is independent of the webhook response.
export async function backgroundResponse(work: Promise<unknown>) {
  await work;
  return Response.json(true);
}

// Controls stay in the execution request so an abort reaches the original
// controller even when the stop request lands on another Worker.
export function monitorTurn(
  id: string,
  done: Promise<unknown>,
  stop: () => unknown,
  snapshot?: () => unknown
) {
  let busy = false,
    previous = '';
  const timer = setInterval(async () => {
    if (busy) return;
    busy = true;
    try {
      const status = (await (
        await call('/' + id + '?control=1')
      ).json()) as TurnInfo;
      if (status.cancel) {
        clearInterval(timer);
        await stop();
        return;
      }
      if (snapshot) {
        const value = snapshot();
        const encoded = JSON.stringify(value);
        if (encoded !== previous) {
          await (await call('/' + id + '/snapshot', 'POST', value)).json();
          previous = encoded;
        }
      }
    } catch {
      console.warn('[turn] control connection interrupted');
    } finally {
      busy = false;
    }
  }, 1500);
  const clear = () => clearInterval(timer);
  void done.then(clear, clear);
}

export async function batchMessages<T>(key: string, message: T): Promise<T[]> {
  return (await call('/batch', 'POST', { key, message })).json();
}

// Publish the product-specific SSE (including files, tools and billing)
// separately from the raw, resumable FastClaw completion streams.
async function publish(id: string, res: Response) {
  const reader = res.body?.getReader();
  let offset = 0;
  const mime = res.headers.get('content-type')?.startsWith('text/event-stream')
    ? 'sse'
    : 'json';
  async function send(bytes: Uint8Array) {
    const path =
      '/' +
      id +
      '/output?offset=' +
      offset +
      '&code=' +
      res.status +
      '&format=' +
      mime;
    for (let attempt = 0; ; attempt++) {
      try {
        await (await call(path, 'POST', bytes)).json();
        break;
      } catch (err) {
        if (attempt === 2) throw err;
      }
    }
    offset += bytes.byteLength;
  }
  if (!reader) {
    await send(new Uint8Array());
    return;
  }
  let pending: Uint8Array[] = [];
  let size = 0;
  let last = 0;
  let sending: Promise<void> | undefined;
  let failure: unknown;
  function flush() {
    if (!size || sending || failure) return;
    const buffer = new Uint8Array(size);
    let i = 0;
    for (const chunk of pending) {
      buffer.set(chunk, i);
      i += chunk.length;
    }
    pending = [];
    size = 0;
    last = Date.now();
    sending = send(buffer)
      .catch((err) => {
        failure = err;
      })
      .finally(() => {
        sending = undefined;
      });
  }
  const timer = setInterval(flush, 350);
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      // Drain the local handler to let it settle even if replay storage fails.
      if (failure) continue;
      for (let n = 0; n < value.length; n += 262144) {
        const chunk = value.subarray(n, n + 262144);
        size += chunk.length;
        pending.push(chunk);
        if (size >= 524288) {
          await sending;
          flush();
        } else if (Date.now() - last >= 350) flush();
      }
    }
  } finally {
    clearInterval(timer);
    await sending;
  }
  flush();
  await sending;
  if (failure) throw failure;
  if (!offset) await send(new Uint8Array());
}

export async function finishTurn(id: string, state: 'completed' | 'failed') {
  await (await call('/' + id + '/finish?state=' + state, 'POST')).json();
}

export async function pullTurn(
  id: string,
  execute: (job: TurnJob, id: string) => Promise<Response>
) {
  const claimed = await call('/' + id + '/claim', 'POST').catch((err) => {
    if (err.status === 409 || err.status === 404) return null;
    throw err;
  });
  if (!claimed) return 'skipped';
  try {
    const envelope = (await claimed.json()) as TurnJob;
    const { data, tag: signature } = envelope.payload as {
      data: string;
      tag: string;
    };
    if (
      typeof data !== 'string' ||
      typeof signature !== 'string' ||
      !/^[a-f0-9]{64}$/.test(signature) ||
      !timingSafeEqual(
        Buffer.from(tag(data), 'hex'),
        Buffer.from(signature, 'hex')
      )
    )
      throw new Error('Invalid job');
    const { job, issued } = JSON.parse(data) as {
      job: TurnJob;
      issued: number;
    };
    if (
      !Number.isFinite(issued) ||
      Math.abs(Date.now() - issued) > 31 * 60000 ||
      job.nonce !== envelope.nonce ||
      job.user !== envelope.user ||
      job.session !== envelope.session ||
      job.kind !== envelope.kind
    )
      throw new Error('Invalid job scope');
    const ok = await withinTurn(id, async () => {
      const res = await execute(job, id);
      await publish(id, res);
      return res.ok;
    });
    return ok ? 'completed' : 'failed';
  } catch {
    console.error('[turn] product processing failed', id);
    return 'failed';
  }
}
