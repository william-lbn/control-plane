import type { APIRequestContext } from '@playwright/test';
import { open } from 'node:fs/promises';
import assert from 'node:assert/strict';
import { afterSnapshot, issuedSubscriber, isolationScope } from './stream-isolation';
import { snapshotReceipt, type DeliveryOrder } from './order-delivery';

type Site = { project_id: string; branch_id: string; origin: string };
type Check = {
  url: URL;
  binding: string;
  order: DeliveryOrder;
  dispatch: { invocation: string; event: string };
};
async function subscribe(url: URL, token: string, signal: AbortSignal) {
  return fetch(url, {
    method: 'GET',
    redirect: 'error',
    credentials: 'omit',
    cache: 'no-store',
    signal,
    headers: { Authorization: 'Bearer ' + token, Accept: 'text/event-stream' },
  });
}
async function rejected(url: URL, token: string, status: 401 | 403) {
  const response = await subscribe(url, token, AbortSignal.timeout(90000));
  try {
    assert(
      response.status === status &&
        !response.headers.get('content-type')?.includes('text/event-stream'),
    );
  } finally {
    await response.body?.cancel();
  }
}

// A complete snapshot and a later heartbeat establish an active stream.
// Only natural EOF after revoke qualifies. Interrupted reads reject.
async function observe(response: Response, check: Check, revoke: () => Promise<void>) {
  assert(
    response.status === 200 &&
      response.body &&
      response.headers.get('content-type')?.split(';')[0] === 'text/event-stream',
  );
  const decoder = new TextDecoder('utf-8', { fatal: true });
  const reader = response.body.getReader();
  let pending = '',
    observed = false,
    revoking = false,
    size = 0;
  try {
    for (;;) {
      const chunk = await reader.read();
      if (chunk.done) {
        assert(revoking);
        afterSnapshot(pending + decoder.decode(), true);
        return;
      }
      size += chunk.value.byteLength;
      assert(size <= 64 * 1024);
      pending = (pending + decoder.decode(chunk.value, { stream: true })).replaceAll('\r\n', '\n');
      if (revoking) {
        pending = afterSnapshot(pending);
        continue;
      }
      let end;
      while ((end = pending.indexOf('\n\n')) >= 0) {
        const frame = pending.slice(0, end);
        pending = pending.slice(end + 2);
        if (!frame.startsWith(':')) {
          assert(!observed);
          snapshotReceipt(frame, check.order, check.dispatch);
          observed = true;
        } else {
          afterSnapshot(frame + '\n\n', true);
          if (observed && frame === ': keepalive') {
            pending = afterSnapshot(pending);
            await revoke();
            revoking = true;
            break;
          }
        }
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
}

export async function checkStreamIsolation(
  operator: APIRequestContext,
  site: Site,
  file: string,
  input: unknown,
  check: Check,
) {
  let stage = 'bound test branch';
  try {
    const grant = isolationScope(input, check.binding, site.branch_id);
    assert(
      check.url.origin === site.origin &&
        check.url.protocol === 'https:' &&
        check.url.pathname.startsWith('/realtime/v1/' + site.branch_id + '/queries/'),
    );
    const project = '/api/v1/projects/' + site.project_id;
    const other = await operator.get(project + '/branches/' + grant.other, { maxRedirects: 0 });
    assert(other.status() === 200);
    const row = await other.json();
    assert(
      row.project_id === site.project_id &&
        row.id === grant.other &&
        row.state === 'ready' &&
        !row.deleted_at,
    );
    const csrf = (await operator.storageState()).cookies.find(
      (c) => c.name === 'neon_v2_csrf',
    )?.value;
    assert(csrf);
    const base = project + '/branches/' + site.branch_id + '/credentials';
    const name = 'subscription-' + grant.request;
    const headers = { 'X-CSRF-Token': csrf, Origin: site.origin };
    stage = 'exclusive subscription intent';
    const receipt = await open(file + '.intent', 'wx', 0o600);
    try {
      await receipt.writeFile(JSON.stringify({ binding: check.binding, request: grant.request }));
      await receipt.sync();
    } finally {
      await receipt.close();
    }
    stage = 'issue disposable subscriber';
    const issued = await operator.post(base, {
      maxRedirects: 0,
      maxRetries: 0,
      headers: { ...headers, 'Idempotency-Key': 'issue-' + grant.request },
      data: {
        name,
        scopes: ['realtime:subscribe'],
        branch_scope: 'self',
        allowed_models: [],
        expires_at: new Date(Date.now() + 15 * 60000).toISOString(),
      },
    });
    assert(issued.status() === 201);
    const temp = issuedSubscriber(await issued.json(), site.project_id, site.branch_id, name);
    let submitted = false;
    async function revoke() {
      assert(!submitted);
      submitted = true;
      stage = 'revoke disposable subscriber';
      const result = await operator.delete(base + '/' + temp.id, {
        maxRedirects: 0,
        maxRetries: 0,
        headers: {
          ...headers,
          'Idempotency-Key': 'revoke-' + grant.request,
          'If-Match': '"' + temp.generation + '"',
        },
      });
      assert(result.status() === 200);
      const meta = (await result.json()).credential;
      assert(
        meta.id === temp.id && meta.state === 'revoked' && meta.generation === temp.generation + 1,
      );
      stage = 'server stream closure';
    }
    try {
      stage = 'other branch denial';
      const foreign = new URL(check.url);
      foreign.pathname = foreign.pathname.replace(
        '/' + site.branch_id + '/',
        '/' + grant.other + '/',
      );
      await rejected(foreign, temp.token, 403);
      stage = 'live order subscription';
      const signal = AbortSignal.timeout(90000);
      await observe(await subscribe(check.url, temp.token, signal), check, revoke);
      assert(!signal.aborted && Date.now() < temp.expires);
      stage = 'revoked subscription denial';
      await rejected(check.url, temp.token, 401);
      assert(Date.now() < temp.expires);
      return { scope: 'self', other_branch: 403, server_eof: true, revoked: 401 };
    } finally {
      if (!submitted) {
        const failed = stage;
        await revoke();
        stage = failed;
      }
    }
  } catch {
    throw Error('Subscription isolation unconfirmed at ' + stage);
  }
}
