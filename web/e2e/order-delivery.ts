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

export function dispatchReceipt(
  row: Dispatch,
  s: DeliveryScope,
  file: ReturnType<typeof receiptObject>,
) {
  assert(
    row.type === 'storage_object_created' &&
      row.trigger_id === s.trigger_id &&
      row.trigger_version_token === s.trigger_version &&
      row.object_event_id === s.event_id &&
      row.parent_invocation_id === null &&
      typeof row.id === 'string' &&
      /^fti_[a-f0-9]{64}$/.test(row.id) &&
      row.logical_invocation_id === row.id &&
      row.object.bucket_name === s.bucket &&
      row.object.object_key === s.object_key &&
      row.object.sha256 === file.sha256 &&
      row.object.size === file.size &&
      row.state === 'succeeded' &&
      Number.isSafeInteger(row.application_status) &&
      row.application_status >= 200 &&
      row.application_status < 300 &&
      Number.isSafeInteger(row.attempts) &&
      row.attempts > 0,
    'Missing a successful original dispatch for the matching object',
  );
  return {
    invocation: row.id,
    event: row.object_event_id,
    attempts: row.attempts,
    status: row.application_status,
  };
}

// Realtime currently emits one JSON data line per signed SSE frame. Do not
// treat a heartbeat, a resumed change or an unscoped multi-row result as proof.
export function snapshotReceipt(
  frame: string,
  order: DeliveryOrder,
  dispatch?: { invocation: string; event: string },
) {
  const lines = frame.split('\n');
  const ids = lines.filter((line) => line.startsWith('id: '));
  const data = lines.filter((line) => line.startsWith('data: '));
  assert(
    lines.length === 3 &&
      lines.includes('event: snapshot') &&
      ids.length === 1 &&
      ids[0].slice(4).trim() &&
      data.length === 1,
    'Expected the initial Realtime snapshot',
  );
  const fields = dispatch
    ? {
        id: order.id,
        payload_sha256: order.payload_sha256,
        event_id: dispatch.event,
        invocation_id: dispatch.invocation,
      }
    : { id: order.id, payload_sha256: order.payload_sha256 };
  const { columns, rows } = JSON.parse(data[0].slice(6));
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
  return { cursor_sha256: createHash('sha256').update(ids[0].slice(4)).digest('hex') };
}
