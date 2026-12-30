import assert from 'node:assert/strict';
import test from 'node:test';
import {
  submitNotifiedTurn,
  verifyTurnNotification,
  readNotifiedTurn,
} from './turn-notify.ts';

const apiKey = 'example-test-key';
const credentials = { baseUrl: 'https://gateway.example', apiKey };
const id = 'EXAMPLE123';
const body = JSON.stringify({ task_id: id });
const header =
  't=1720000000,v1=53328e30ee40eec96185c92c85fbbd6980a2fc34c85925ab02c0866cdffa1690';

test('validates Go signature, expiry, wrong key and altered requests', () => {
  const now = 1720000000;
  assert.equal(verifyTurnNotification(body, header, apiKey, now), id);
  assert.equal(verifyTurnNotification(body, header, apiKey, now + 301), null);
  assert.equal(verifyTurnNotification(body, header, 'other', now), null);
  assert.equal(verifyTurnNotification(body + ' ', header, apiKey, now), null);
  assert.equal(
    verifyTurnNotification('{"task_id":"../bad"}', header, apiKey, now),
    null
  );
  assert.equal(verifyTurnNotification(body, null, apiKey, now), null);
});

test('submits a URL, pulls only from the configured origin, skips partial results', async (t) => {
  const job = {
    kind: 'chat',
    nonce: 'n',
    session: 's',
    user: 'u',
    payload: {},
    notify_url: 'https://app.example/notify',
  };
  let state = 'completed';
  let reads = 0;
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    assert.equal(init.headers.Authorization, 'Bearer ' + apiKey);
    assert.equal(init.redirect, 'manual');
    const base = 'https://gateway.example/v1/turns';
    if (url === base) {
      assert.deepEqual(JSON.parse(init.body), job);
      return Response.json({ id, created: true });
    }
    if (url === base + '/' + id)
      return Response.json({ id, state, user: 'u', session: 's' });
    assert.equal(url, base + '/' + id + '/result');
    reads++;
    return new Response('data: [DONE]\n\n');
  });
  assert.equal((await submitNotifiedTurn(credentials, job)).id, id);
  assert.equal(
    await (await readNotifiedTurn(credentials, id)).result.text(),
    'data: [DONE]\n\n'
  );
  state = 'cancelled';
  assert.equal((await readNotifiedTurn(credentials, id)).result, null);
  state = 'failed';
  assert.equal((await readNotifiedTurn(credentials, id)).result, null);
  assert.equal(reads, 1);
  await assert.rejects(readNotifiedTurn(credentials, '../oops'));
});
