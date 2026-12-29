// Only completion calls made by the site's pull worker are detached.
// Keep Node, synchronous API calls and direct client users unchanged.
import { AsyncLocalStorage } from 'node:async_hooks';

const execution = new AsyncLocalStorage<{ id: string; next: number }>();

export function withinTurn<T>(id: string, fn: () => T): T {
  return execution.run({ id, next: 0 }, fn);
}

export async function completionFetch(url: string, init: RequestInit) {
  const run = execution.getStore();
  if (!run) return fetch(url, init);
  const source = new URL(url);
  if (
    source.protocol !== 'https:' ||
    !/^\/v1\/(group-)?chat\/completions$/.test(source.pathname)
  )
    throw new Error('Invalid FastClaw completion endpoint');
  const headers = new Headers(init.headers);
  const authorization = headers.get('authorization');
  if (!authorization) throw new Error('Missing FastClaw User key');
  const payload = JSON.parse(String(init.body));
  const user = payload.user || headers.get('x-fastclaw-end-user');
  if (!user) throw new Error('Missing FastClaw end user');
  const key = headers.get('x-fastclaw-session-key') || '';
  const base = source.origin + '/v1/turns';
  const request = JSON.stringify({
    kind: source.pathname.includes('group-chat') ? 'group' : 'chat',
    parent: run.id,
    nonce: run.id + '-' + run.next++,
    session: key || payload.room_id || run.id,
    sessionKey: key,
    agent: headers.get('x-fastclaw-agent-id') || '',
    channel: headers.get('x-fastclaw-channel') || '',
    user,
    payload,
  });
  const signal = init.signal;
  const opts = {
    headers: {
      Authorization: authorization,
      'Content-Type': 'application/json',
    },
    redirect: 'manual' as const,
  };
  // Retry an ambiguous submission with exactly the same nonce.
  const post = () =>
    fetch(base, {
      ...opts,
      method: 'POST',
      body: request,
      signal: AbortSignal.timeout(10000),
    });
  signal?.throwIfAborted();
  const accepted = await post().catch(() => post());
  if (!accepted.ok) return accepted;
  const { id } = (await accepted.json()) as { id: string };
  if (typeof id !== 'string' || !/^[A-Za-z0-9_-]{1,64}$/.test(id))
    throw new Error('Invalid FastClaw turn');
  const target = base + '/' + id;
  const stop = () => {
    void fetch(target, {
      ...opts,
      method: 'DELETE',
      signal: AbortSignal.timeout(5000),
    })
      .then((r) => r.body?.cancel())
      .catch(() => {});
  };
  if (signal?.aborted) {
    stop();
    signal.throwIfAborted();
  }
  signal?.addEventListener('abort', stop, { once: true });
  const cleanup = () => signal?.removeEventListener('abort', stop);
  let offset = 0;
  const open = () =>
    fetch(target + '/stream?offset=' + offset, { ...opts, signal });
  let res: Response;
  try {
    res = await open().catch(() => open());
  } catch (err) {
    cleanup();
    throw err;
  }
  if (!res.ok || !res.body) {
    cleanup();
    return res;
  }
  const status = res.status;
  let reader = res.body.getReader();
  let retries = 0;
  return new Response(
    new ReadableStream<Uint8Array>({
      async pull(controller) {
        try {
          for (;;) {
            try {
              const part = await reader.read();
              if (!part.done) {
                offset += part.value.byteLength;
                controller.enqueue(part.value);
                return;
              }
              cleanup();
              controller.close();
              return;
            } catch (err) {
              if (signal?.aborted || ++retries > 3) throw err;
              const resumed = await open();
              if (resumed.status !== status || !resumed.body) throw err;
              reader = resumed.body.getReader();
            }
          }
        } catch (err) {
          cleanup();
          controller.error(err);
        }
      },
      cancel(reason) {
        cleanup();
        return reader.cancel(reason);
      },
    }),
    { status, headers: res.headers }
  );
}
