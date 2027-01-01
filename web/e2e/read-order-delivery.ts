import { checkStreamIsolation } from './check-stream-isolation';
import type { APIRequestContext } from '@playwright/test';
import { verifyEffect } from './order-effect';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { constants } from 'node:fs';
import { open } from 'node:fs/promises';
import {
  beforeDelivery,
  changeReceipt,
  dispatchReceipt,
  receiptObject,
  snapshotReceipt,
  validateScope,
  type DeliveryOrder,
  type DeliveryScope,
} from './order-delivery';

type Access = DeliveryScope & { download_token: string; subscription_token: string };
type Reader = (path: string) => Promise<any>;
type Site = {
  origin: string;
  project_id: string;
  branch_id: string;
  writer_id: string;
  schema: string;
  database: string;
};

async function privateRecord(file: string) {
  const handle = await open(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const info = await handle.stat();
    assert(info.isFile() && !(info.mode & 0o077) && info.size > 0 && info.size <= 64 * 1024);
    return JSON.parse(await handle.readFile('utf8'));
  } finally {
    await handle.close();
  }
}

async function scopedAccess(file: string, binding: string): Promise<Access> {
  const access = await privateRecord(file);
  validateScope(access, binding);
  for (const token of [access.download_token, access.subscription_token]) {
    assert(typeof token === 'string' && /^[!-~]+$/.test(token));
  }
  assert(access.download_token !== access.subscription_token);
  return access;
}

// Never send Console cookies to the application paths. Never log a URL,
// authorization value, raw object, cursor, or exception from the HTTP client.
async function readBody(url: URL, subscription?: string, cursor?: string) {
  if (cursor !== undefined) assert(subscription && /^[!-~]+$/.test(cursor));
  const signal = AbortSignal.timeout(90000);
  const response = await fetch(url, {
    method: 'GET',
    redirect: 'error',
    cache: 'no-store',
    credentials: 'omit',
    signal,
    headers: subscription
      ? {
          Authorization: 'Bearer ' + subscription,
          Accept: 'text/event-stream',
          ...(cursor === undefined ? {} : { 'Last-Event-ID': cursor }),
        }
      : {},
  });
  assert(response.body);
  const reader = response.body.getReader();
  try {
    assert(response.status === 200);
    if (subscription) {
      assert(response.headers.get('content-type')?.split(';')[0] === 'text/event-stream');
    }
    let body = Buffer.alloc(0);
    for (;;) {
      const { done, value } = await reader.read();
      if (done) {
        assert(!subscription);
        return body;
      }
      assert(body.length + value.byteLength <= 64 * 1024);
      body = Buffer.concat([body, value]);
      if (!subscription) continue;
      // Keep partial frames across TCP chunks, including split UTF-8 sequences.
      const text = body.toString('utf8').replaceAll('\r\n', '\n');
      for (const frame of text.split('\n\n').slice(0, -1)) {
        if (frame && !frame.startsWith(':')) return Buffer.from(frame);
      }
    }
  } finally {
    await reader.cancel();
  }
}

type Stream = Pick<
  Access,
  'binding_sha256' | 'query_id' | 'query_name' | 'source_id' | 'subscription_token'
>;

function streamURL(s: Stream, site: Site, order: DeliveryOrder) {
  const url = new URL('/realtime/v1/' + site.branch_id + '/queries/' + s.query_name, site.origin);
  assert(url.protocol === 'https:' && url.origin === site.origin);
  url.searchParams.set('arg', order.id);
  return url;
}

function streamBinding(s: Stream, site: Site, order: DeliveryOrder) {
  return createHash('sha256')
    .update(
      JSON.stringify([
        s.binding_sha256,
        s.source_id,
        s.query_id,
        s.query_name,
        site.origin,
        site.branch_id,
        site.writer_id,
        site.database,
        order.id,
        order.payload_sha256,
      ]),
    )
    .digest('hex');
}

// Read the original application order before uploading its object. The only
// persistent cursor is an exclusive private file on the operator host.
export async function captureOrderStream(
  file: string,
  site: Site,
  order: DeliveryOrder,
  binding: string,
  read: Reader,
) {
  try {
    const s: Stream = await privateRecord(file);
    assert(s.binding_sha256 === binding);
    assert(typeof s.subscription_token === 'string' && /^[!-~]+$/.test(s.subscription_token));
    assert(typeof s.source_id === 'string' && /^rts_[a-f0-9]{24}$/.test(s.source_id));
    assert(typeof s.query_id === 'string' && /^rtq_[a-f0-9]{24}$/.test(s.query_id));
    assert(typeof s.query_name === 'string' && /^[a-z][a-z0-9_-]{0,47}$/.test(s.query_name));
    const base = '/api/v1/projects/' + site.project_id + '/branches/' + site.branch_id;
    const [sources, queries] = await Promise.all([
      read(base + '/realtime/sources'),
      read(base + '/realtime/sources/' + s.source_id + '/queries'),
    ]);
    checkStream(sources, queries, site, s);
    const frame = await readBody(streamURL(s, site, order), s.subscription_token);
    const fence = beforeDelivery(frame.toString('utf8'));
    const key = streamBinding(s, site, order);
    const handle = await open(file + '.resume', 'wx', 0o600);
    try {
      await handle.writeFile(JSON.stringify({ key, frame: frame.toString('utf8') }));
      await handle.sync();
    } finally {
      await handle.close();
    }
    return { key, cursor_sha256: fence.cursor_sha256 };
  } catch {
    throw Error('Unable to retain the initial Realtime order position');
  }
}

function checkStream(
  sources: any,
  queries: any,
  site: Site,
  s: Pick<DeliveryScope, 'source_id' | 'query_id' | 'query_name'>,
) {
  for (const [list, expected] of [
    [sources, s.source_id],
    [queries, s.query_id],
  ] as const) {
    assert(list.enabled === true && Array.isArray(list.items));
    const rows = list.items.filter((item: { id: string }) => item.id === expected);
    assert(rows.length === 1 && rows[0].state === 'ready' && rows[0].writer_id === site.writer_id);
    if (expected === s.source_id) assert(rows[0].database_name === site.database);
    if (expected === s.query_id) assert(rows[0].query_name === s.query_name);
  }
}

async function checkSite(
  read: Reader,
  base: string,
  site: Site,
  s: DeliveryScope,
  order: DeliveryOrder,
) {
  // Requests are parallel, but service identity is never positional.
  const paths = {
    storage: base + '/storage',
    fn: base + '/functions/' + s.function_slug,
    triggerInfo: base + '/functions-triggers/' + s.trigger_id,
    sources: base + '/realtime/sources',
    queries: base + '/realtime/sources/' + s.source_id + '/queries',
  };
  const { storage, fn, triggerInfo, sources, queries } = Object.fromEntries(
    await Promise.all(
      Object.entries(paths).map(async ([name, path]) => [name, await read(path)] as const),
    ),
  );
  assert(
    storage.branch_id === site.branch_id &&
      storage.endpoint_id === site.writer_id &&
      storage.driver_enabled === true &&
      storage.state === 'active' &&
      storage.generation === s.storage_generation,
  );
  assert(
    typeof site.database === 'string' &&
      site.database.length > 0 &&
      fn.driver_enabled === true &&
      fn.project_id === site.project_id &&
      fn.branch_id === site.branch_id &&
      fn.sql_schema === site.schema &&
      fn.database_name === site.database &&
      fn.slug === s.function_slug &&
      typeof fn.id === 'string' &&
      /^fnc_[a-f0-9]{16}$/.test(fn.id) &&
      typeof fn.version_token === 'string' &&
      /^[1-9][0-9]*$/.test(fn.version_token) &&
      typeof fn.active_deployment_id === 'string' &&
      /^fdp_[a-f0-9]{16}$/.test(fn.active_deployment_id) &&
      fn.target_deployment_id === null &&
      fn.state === 'active' &&
      fn.public_enabled === false &&
      fn.idle_enabled === false &&
      fn.idle_suspended === false &&
      fn.invocation_url === null,
  );
  const trigger = triggerInfo.trigger;
  assert(
    triggerInfo.private_object_events === true &&
      triggerInfo.object_events_enabled === true &&
      triggerInfo.private_policy_current === true &&
      trigger.trigger_id === s.trigger_id &&
      trigger.version_token === s.trigger_version &&
      trigger.private_deployment_id === fn.active_deployment_id &&
      trigger.enabled === true &&
      trigger.type === 'storage_object_created' &&
      trigger.function_slug === s.function_slug &&
      trigger.storage_object_created.bucket_name === s.bucket &&
      typeof trigger.storage_object_created.prefix === 'string' &&
      trigger.function_path === '/uploaded' &&
      trigger.inherited === false &&
      s.object_key ===
        trigger.storage_object_created.prefix + order.id + '/' + order.payload_sha256 + '.json',
  );
  checkStream(sources, queries, site, s);
  return { id: fn.id, version: fn.version_token, active_deployment: fn.active_deployment_id };
}

async function originalDispatch(read: Reader, base: string, s: DeliveryScope) {
  // The upload transaction supplied the event ID. Query the same trigger's
  // original logical occurrence, even after a redrive or many newer objects.
  const query = new URLSearchParams({ original_object_event_id: s.event_id });
  const page = await read(base + '/functions-triggers/' + s.trigger_id + '/invocations?' + query);
  assert(
    page.original_object_event_id === s.event_id &&
      page.next_after === null &&
      Array.isArray(page.items) &&
      page.items.length === 1,
  );
  return page.items[0];
}

async function readAcceptedRedrive(read: Reader, path: string, accepted: string) {
  const seen = new Set<string>();
  let url = path;
  for (;;) {
    const page = await read(url);
    assert(Array.isArray(page.items));
    const matches = page.items.filter((item: { id: string }) => item.id === accepted);
    if (matches.length === 1) return matches[0];
    assert.equal(matches.length, 0);
    const cursor = page.next_after;
    assert(typeof cursor === 'string' && cursor && !seen.has(cursor), 'Missing accepted redrive');
    seen.add(cursor);
    url = path + '?' + new URLSearchParams({ after: cursor });
  }
}

export async function readOrderDelivery(
  file: string,
  site: Site,
  order: DeliveryOrder,
  binding: string,
  read: Reader,
  readEffect: () => Promise<unknown>,
  streamFile?: string,
  isolation?: { file: string; operator: APIRequestContext },
  acceptedRedrive?: string,
) {
  let stage = 'private inputs';
  try {
    const s = await scopedAccess(file, binding);
    const base = '/api/v1/projects/' + site.project_id + '/branches/' + site.branch_id;
    stage = 'original service scope';
    const handler = await checkSite(read, base, site, s, order);
    stage = 'Storage receipt';
    const object = new URL('/storage/v1/' + site.branch_id + '/' + s.bucket, site.origin);
    object.searchParams.set('key', s.object_key);
    object.searchParams.set('token', s.download_token);
    const downloaded = receiptObject(await readBody(object), order);
    stage = 'Functions dispatch';
    const occurrence = await originalDispatch(read, base, s);
    assert(occurrence.private_deployment_id === handler.active_deployment);
    let delivery = occurrence;
    if (acceptedRedrive !== undefined) {
      stage = 'accepted redrive for the original event';
      assert.match(acceptedRedrive, /^fti_[a-f0-9]{64}$/);
      assert(occurrence.redrive_succeeded === true && occurrence.redrive_active === false);
      const list = base + '/functions-triggers/' + s.trigger_id + '/invocations';
      delivery = await readAcceptedRedrive(read, list, acceptedRedrive);
      assert(delivery.private_deployment_id === handler.active_deployment);
    }
    const dispatch = dispatchReceipt(
      occurrence,
      s,
      downloaded,
      acceptedRedrive === undefined ? undefined : { accepted: acceptedRedrive, child: delivery },
    );
    // The physical delivery ID links the request journal to its final attempt.
    stage = 'completed request for the final Functions attempt';
    const final = delivery.successful_attempt;
    assert(
      final &&
        dispatch.attempts <= 3 &&
        final.attempt === dispatch.attempts &&
        final.function_id === handler.id &&
        final.deployment_id === handler.active_deployment &&
        typeof final.instance_id === 'string' &&
        /^fni_[a-f0-9]{16}$/.test(final.instance_id) &&
        typeof final.request_event_id === 'string' &&
        /^fre_[a-f0-9]{24}$/.test(final.request_event_id) &&
        final.request_id === delivery.id + '-' + dispatch.attempts &&
        final.channel === 'object_storage' &&
        final.method === 'POST' &&
        final.outcome === 'completed' &&
        final.application_status === dispatch.status &&
        Number.isSafeInteger(final.response_bytes) &&
        final.response_bytes >= 0 &&
        final.response_bytes === delivery.response_bytes &&
        typeof final.finished_at === 'string' &&
        Number.isFinite(Date.parse(final.finished_at)),
    );
    stage = 'application effect';
    const effect = verifyEffect(await readEffect(), order, s, dispatch, downloaded);
    const stream = streamURL(s, site, order);
    let replay;
    if (streamFile) {
      stage = 'Realtime reconnect';
      const saved = await privateRecord(streamFile + '.resume');
      assert(saved.key === streamBinding(s, site, order));
      const start = beforeDelivery(saved.frame);
      const change = await readBody(stream, s.subscription_token, start.cursor);
      replay = changeReceipt(change.toString('utf8'), order, dispatch, start.cursor_sha256);
    }
    let lifecycle;
    if (isolation) {
      assert(replay);
      stage = 'subscriber isolation';
      const plan = await privateRecord(isolation.file);
      try {
        lifecycle = await checkStreamIsolation(isolation.operator, site, isolation.file, plan, {
          url: stream,
          binding,
          order,
          dispatch,
        });
      } catch (e) {
        if (e instanceof Error && e.message.startsWith('Subscription isolation unconfirmed at '))
          stage = e.message;
        throw e;
      }
    }
    stage = 'Realtime snapshot';
    const frame = await readBody(stream, s.subscription_token);
    const live = snapshotReceipt(frame.toString('utf8'), order, dispatch);
    stage = 'final service scope';
    assert.deepEqual(await checkSite(read, base, site, s, order), handler);
    return {
      binding_sha256: binding,
      storage_generation: s.storage_generation,
      object: downloaded,
      trigger: s.trigger_id,
      trigger_version: s.trigger_version,
      dispatch,
      successful_attempt: {
        attempt: final.attempt,
        deployment_id: final.deployment_id,
        instance_id: final.instance_id,
        request_id: final.request_id,
        request_event_id: final.request_event_id,
        finished_at: final.finished_at,
      },
      handler,
      effect,
      source: s.source_id,
      query: s.query_id,
      snapshot: live,
      ...(replay ? { replay } : {}),
      ...(lifecycle ? { lifecycle } : {}),
    };
  } catch {
    throw Error('Original order delivery unconfirmed at ' + stage);
  }
}
