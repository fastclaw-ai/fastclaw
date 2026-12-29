// Shared server-only client. Source: fastclaw/sdk/turns.ts
import { createHmac, timingSafeEqual } from 'node:crypto';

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

function settings() {
  const {
    FASTCLAW_TURN_URL: url,
    FASTCLAW_TURN_APP: app,
    FASTCLAW_TURN_SECRET: secret,
  } = process.env;
  if (!url && !app && !secret) return null;
  if (
    !url ||
    !app ||
    !secret ||
    secret.length < 32 ||
    new URL(url).protocol !== 'https:' ||
    new URL(url).origin !== url
  )
    throw new Error('Invalid FastClaw turn settings');
  return { url, app, secret };
}
export const sharedTurns = () => Boolean(settings());

async function call(
  path: string,
  method = 'GET',
  value?: unknown,
  stream = false
) {
  const cfg = settings();
  if (!cfg) throw new Error('FastClaw turns disabled');
  const res = await fetch(cfg.url + '/v1/turns' + path, {
    method,
    redirect: 'manual',
    headers: {
      Authorization: 'Bearer ' + cfg.secret,
      'X-Turn-App': cfg.app,
      'Content-Type': 'application/json',
    },
    body: value === undefined ? undefined : JSON.stringify(value),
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
export async function submitTurn(job: TurnJob) {
  const result = (await (await call('', 'POST', job)).json()) as { id: string };
  if (!/^[a-zA-Z0-9_-]{1,64}$/.test(result.id))
    throw new Error('Invalid FastClaw job ID');
  return result.id;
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

// Keep an actual response open during non-interactive jobs. No untracked
// promise or dependency on the lifetime of the incoming browser/webhook.
export function backgroundResponse(work: Promise<unknown>) {
  return new Response(
    new ReadableStream({
      async start(controller) {
        const ping = setInterval(() => {
          try {
            controller.enqueue(new Uint8Array([32]));
          } catch {
            clearInterval(ping);
          }
        }, 10000);
        try {
          await work;
          controller.enqueue(new TextEncoder().encode('true'));
          controller.close();
        } catch (err) {
          console.error('[turn] execution failed', err);
          controller.error(new Error('Turn failed'));
        } finally {
          clearInterval(ping);
        }
      },
    }),
    {
      headers: {
        'Content-Type': 'application/json',
        'Cache-Control': 'no-store',
      },
    }
  );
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

export async function receiveTurn(
  req: Request,
  execute: (job: TurnJob, id: string) => Promise<Response>
) {
  const cfg = settings();
  if (!cfg || req.method !== 'POST') return new Response(null, { status: 404 });
  const sig = req.headers.get('x-turn-signature') || '';
  if (
    !/^[0-9a-f]{64}$/.test(sig) ||
    Number(req.headers.get('content-length') || 0) > 1024
  )
    return new Response(null, { status: 401 });
  const reader = req.body?.getReader();
  if (!reader) return new Response(null, { status: 401 });
  const bytes = new Uint8Array(1024);
  let size = 0;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    if (size + value.length > bytes.length) {
      await reader.cancel();
      return new Response(null, { status: 413 });
    }
    bytes.set(value, size);
    size += value.length;
  }
  const body = new TextDecoder().decode(bytes.subarray(0, size));
  const expected = createHmac('sha256', cfg.secret).update(body).digest();
  if (!timingSafeEqual(expected, Buffer.from(sig, 'hex')))
    return new Response(null, { status: 401 });
  const { id, phase, time } = JSON.parse(body);
  if (
    !/^[A-Za-z0-9_-]{1,64}$/.test(id) ||
    !Number.isFinite(+time) ||
    Math.abs(Date.now() / 1000 - time) > 120
  )
    return new Response(null, { status: 401 });
  // Settlement is part of execution, never repeat it on completion delivery.
  if (phase !== 'execute') {
    if (phase === 'failed')
      console.warn('[turn] FastClaw reported failure', id);
    return new Response(null, { status: 204 });
  }
  const job = (await (
    await call('/' + id + '/claim', 'POST')
  ).json()) as TurnJob;
  return execute(job, id);
}

export async function batchMessages<T>(key: string, message: T): Promise<T[]> {
  return (await call('/batch', 'POST', { key, message })).json();
}
