// Server-side helpers for individual FastClaw completions. Never give a
// browser the User API key or use an origin taken from a notification.
import { createHmac, timingSafeEqual } from 'node:crypto';

type Credentials = { baseUrl: string; apiKey: string };
type NativeTurn = {
  kind: 'chat' | 'group';
  user: string;
  session: string;
  nonce: string;
  payload: Record<string, unknown>;
  notify_url: string;
  agent?: string;
  channel?: string;
  sessionKey?: string;
};
const validId = /^[a-zA-Z0-9_-]{1,64}$/;

function api(
  { baseUrl, apiKey }: Credentials,
  path: string,
  body?: NativeTurn
) {
  const url = new URL(baseUrl);
  if (
    url.protocol !== 'https:' ||
    url.origin !== baseUrl.replace(/\/+$/, '') ||
    !apiKey.trim()
  )
    throw new Error('Invalid FastClaw configuration');
  return fetch(url.origin + '/v1/turns' + path, {
    method: body ? 'POST' : 'GET',
    headers: {
      Authorization: 'Bearer ' + apiKey.trim(),
      'Content-Type': 'application/json',
    },
    redirect: 'manual',
    body: body && JSON.stringify(body),
    signal: AbortSignal.timeout(10000),
  });
}

// Reuse the nonce if the HTTP response is lost. Persist the returned id
// alongside the product's own order/message before processing a notification.
export async function submitNotifiedTurn(
  credentials: Credentials,
  job: NativeTurn
) {
  if (!job.notify_url) throw new Error('Missing notify_url');
  const response = await api(credentials, '', job);
  if (!response.ok)
    throw new Error('FastClaw submission failed: ' + response.status);
  const result = (await response.json()) as { id: string; created: boolean };
  if (typeof result.id !== 'string' || !validId.test(result.id))
    throw new Error('Invalid FastClaw task ID');
  return result;
}

// Verify the unmodified POST body before looking up any task. A notification
// can be repeated, so use a durable task_id guard for settlement and delivery.
export function verifyTurnNotification(
  body: string,
  header: string | null,
  apiKey: string,
  now = Math.floor(Date.now() / 1000)
): string | null {
  const match = /^t=(\d{1,12}),v1=([0-9a-f]{64})$/.exec(header ?? '');
  if (
    !apiKey.trim() ||
    !match ||
    Math.abs(now - Number(match[1])) > 300 ||
    body.length > 512
  )
    return null;
  let id: unknown;
  try {
    id = JSON.parse(body)?.task_id;
  } catch {
    return null;
  }
  if (typeof id !== 'string' || !validId.test(id)) return null;
  const secret = createHmac('sha256', apiKey.trim())
    .update('fastclaw.turn.notify.v1\0' + id)
    .digest();
  const expected = createHmac('sha256', secret)
    .update(match[1] + '.' + body)
    .digest();
  return timingSafeEqual(expected, Buffer.from(match[2], 'hex')) ? id : null;
}

// Call only after checking that the product knows this ID. A cancelled task
// can have partial output, so always read the terminal state first.
export async function readNotifiedTurn(credentials: Credentials, id: string) {
  if (!validId.test(id)) throw new Error('Invalid FastClaw task ID');
  const status = await api(credentials, '/' + id);
  if (!status.ok) throw new Error('FastClaw status failed: ' + status.status);
  const task = (await status.json()) as {
    id: string;
    user: string;
    session: string;
    state: 'completed' | 'cancelled' | 'failed';
  };
  if (
    task.id !== id ||
    !['completed', 'cancelled', 'failed'].includes(task.state)
  )
    throw new Error('FastClaw turn not settled');
  if (task.state !== 'completed') return { task, result: null };
  const result = await api(credentials, '/' + id + '/result');
  if (!result.ok || result.status === 202)
    throw new Error('FastClaw result unavailable: ' + result.status);
  return { task, result };
}
