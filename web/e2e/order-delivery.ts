import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';

export type DeliveryOrder = { id: string; payload_sha256: string };
export type DeliveryScope = {
  binding_sha256: string;
  storage_generation: number;
  bucket: string;
  object_key: string;
  trigger_id: string;
  trigger_version: string;
  function_slug: string;
  event_id: string;
  source_id: string;
  query_id: string;
  query_name: string;
};

export function validateScope(s: DeliveryScope, binding: string) {
  const matches = (v: string, pattern: RegExp) => typeof v === 'string' && pattern.test(v);
  assert(
    matches(binding, /^[a-f0-9]{64}$/) &&
      s.binding_sha256 === binding &&
      Number.isSafeInteger(s.storage_generation) &&
      s.storage_generation > 0 &&
      matches(s.bucket, /^[a-z][a-z0-9-]{1,61}[a-z0-9]$/) &&
      typeof s.object_key === 'string' &&
      Buffer.byteLength(s.object_key) <= 1024 &&
      !/\p{Cc}/u.test(s.object_key) &&
      s.object_key.split('/').every((part) => part && part !== '.' && part !== '..') &&
      matches(s.trigger_id, /^ftr_[a-f0-9]{24}$/) &&
      matches(s.trigger_version, /^[1-9][0-9]*$/) &&
      matches(s.function_slug, /^[a-z0-9]{1,20}$/) &&
      matches(s.event_id, /^soe_[a-f0-9]{32}$/) &&
      matches(s.source_id, /^rts_[a-f0-9]{24}$/) &&
      matches(s.query_id, /^rtq_[a-f0-9]{24}$/) &&
      matches(s.query_name, /^[a-z][a-z0-9_-]{0,47}$/),
    'Expected the original order, delivery and subscription identities',
  );
}

// The producer stores only the public order ID and its subject-bound checksum.
// Exact bytes link the downloaded object to the Function's admitted snapshot.
export function receiptObject(bytes: Buffer, order: DeliveryOrder) {
  const body = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(bytes));
  assert(
    body?.id === order.id &&
      body.payload_sha256 === order.payload_sha256 &&
      Object.keys(body).length === 2,
    'Storage did not return the original order receipt',
  );
  return { sha256: createHash('sha256').update(bytes).digest('hex'), size: bytes.length };
}

type Dispatch = {
  id: string;
  trigger_id: string;
  trigger_version_token: string;
  object_event_id: string;
  logical_invocation_id: string;
  parent_invocation_id: string | null;
  state: string;
  type: string;
  attempts: number;
  application_status: number;
  object: { bucket_name: string; object_key: string; sha256: string; size: number };
};

function assertObjectDispatch(
  row: Dispatch,
  s: DeliveryScope,
  file: ReturnType<typeof receiptObject>,
) {
  assert(
    row.type === 'storage_object_created' &&
      row.trigger_id === s.trigger_id &&
      row.trigger_version_token === s.trigger_version &&
      row.object_event_id === s.event_id &&
      typeof row.id === 'string' &&
      /^fti_[a-f0-9]{64}$/.test(row.id) &&
      row.object.bucket_name === s.bucket &&
      row.object.object_key === s.object_key &&
      row.object.sha256 === file.sha256 &&
      row.object.size === file.size,
    'Dispatch does not match the uploaded object',
  );
}

export function dispatchReceipt(
  row: Dispatch,
  s: DeliveryScope,
  file: ReturnType<typeof receiptObject>,
  recovery?: { accepted: string; child: Dispatch },
) {
  assertObjectDispatch(row, s, file);
  assert(row.parent_invocation_id === null && row.logical_invocation_id === row.id);
  if (recovery) {
    const { accepted, child } = recovery;
    assertObjectDispatch(child, s, file);
    assert(
      (row.state === 'failed' || row.state === 'outcome_unknown') &&
        child.id === accepted &&
        child.id !== row.id &&
        child.parent_invocation_id === row.id &&
        child.logical_invocation_id === row.id,
      'Unconfirmed manual redrive for this original dispatch',
    );
  }
  const delivery = recovery ? recovery.child : row;
  assert(
    delivery.state === 'succeeded' &&
      Number.isSafeInteger(delivery.application_status) &&
      delivery.application_status >= 200 &&
      delivery.application_status < 300 &&
      Number.isSafeInteger(delivery.attempts) &&
      delivery.attempts > 0,
    'Missing a successful dispatch for the matching object',
  );
  // The application and Realtime use the original logical invocation ID.
  return {
    invocation: row.id,
    event: row.object_event_id,
    attempts: delivery.attempts,
    status: delivery.application_status,
  };
}

// Only the operator process retains a resumable cursor. Exported records use its digest.
function eventFrame(frame: string, kind: 'snapshot' | 'change') {
  const lines = frame.split('\n');
  const ids = lines.filter((line) => line.startsWith('id: '));
  const data = lines.filter((line) => line.startsWith('data: '));
  assert(
    lines.length === 3 &&
      lines.includes('event: ' + kind) &&
      ids.length === 1 &&
      /^[!-~]+$/.test(ids[0].slice(4)) &&
      data.length === 1,
    'Unexpected Realtime event',
  );
  const { columns, rows } = JSON.parse(data[0].slice(6));
  return { cursor: ids[0].slice(4), columns, rows };
}

function digestCursor(cursor: string) {
  return createHash('sha256').update(cursor).digest('hex');
}

export function beforeDelivery(frame: string) {
  const { cursor, columns, rows } = eventFrame(frame, 'snapshot');
  const fields = ['id', 'payload_sha256', 'event_id', 'invocation_id'];
  assert(
    Array.isArray(columns) &&
      columns.length === fields.length &&
      fields.every((key) => columns.includes(key)) &&
      Array.isArray(rows) &&
      rows.length === 0,
    'Realtime already contains a delivery or the registered query differs',
  );
  return { cursor, cursor_sha256: digestCursor(cursor) };
}

function deliveryFrame(
  frame: string,
  kind: 'snapshot' | 'change',
  order: DeliveryOrder,
  dispatch?: { invocation: string; event: string },
) {
  const { cursor, columns, rows } = eventFrame(frame, kind);
  const fields = dispatch
    ? {
        id: order.id,
        payload_sha256: order.payload_sha256,
        event_id: dispatch.event,
        invocation_id: dispatch.invocation,
      }
    : { id: order.id, payload_sha256: order.payload_sha256 };
  assert(
    Array.isArray(columns) &&
      columns.length === Object.keys(fields).length &&
      Array.isArray(rows) &&
      rows.length === 1 &&
      Array.isArray(rows[0]) &&
      rows[0].length === columns.length &&
      Object.entries(fields).every(
        ([k, v]) => columns.includes(k) && rows[0][columns.indexOf(k)] === v,
      ),
    'Expected exactly one matching order from Realtime',
  );
  return { cursor_sha256: digestCursor(cursor) };
}

export function snapshotReceipt(
  frame: string,
  order: DeliveryOrder,
  dispatch?: { invocation: string; event: string },
) {
  return deliveryFrame(frame, 'snapshot', order, dispatch);
}

export function changeReceipt(
  frame: string,
  order: DeliveryOrder,
  dispatch: { invocation: string; event: string },
  before: string,
) {
  assert(/^[a-f0-9]{64}$/.test(before));
  const after = deliveryFrame(frame, 'change', order, dispatch);
  assert(after.cursor_sha256 !== before, 'Original cursor was replayed');
  return { before_sha256: before, change_sha256: after.cursor_sha256 };
}
