import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test from 'node:test';
import { admitReceipt } from '../../../examples/functions/order-receipts/index.mjs';

const order = { id: 'sale_1', payload_sha256: 'c'.repeat(64) };
const bytes = Buffer.from(JSON.stringify(order));
const invocation = 'fti_' + 'd'.repeat(64);
const trigger = { id: 'ftr_' + 'a'.repeat(24), name: 'orders', type: 'storage_object_created' };
const data = {
  bucket_name: 'private-orders',
  object_key: 'in/' + order.id + '/' + order.payload_sha256 + '.json',
  event_id: 'soe_' + 'b'.repeat(32),
  size: bytes.length,
  sha256: createHash('sha256').update(bytes).digest('hex'),
};
const body = { version: 1, invocation_id: invocation, trigger, data };

test('order effect maps the complete original trigger without a database client', () => {
  assert.deepEqual(admitReceipt(body, invocation), {
    order_id: order.id,
    payload_sha256: order.payload_sha256,
    trigger_id: trigger.id,
    invocation_id: invocation,
    event_id: data.event_id,
    bucket_name: data.bucket_name,
    object_key: data.object_key,
    object_size: bytes.length,
    object_sha256: data.sha256,
  });
});

test('order effect requires matching platform invocation and envelope version', () => {
  for (const id of [undefined, null, [invocation], 'fti_' + 'e'.repeat(64)]) {
    assert.equal(admitReceipt(body, id), null);
  }
  for (const value of [
    null,
    {},
    { ...body, version: '1' },
    { ...body, invocation_id: [invocation] },
  ]) {
    assert.equal(admitReceipt(value, invocation), null);
  }
});

test('order effect rejects foreign types and ambiguous identifiers', () => {
  for (const patch of [{ type: 'schedule' }, { id: [trigger.id] }, { id: data.event_id }]) {
    assert.equal(admitReceipt({ ...body, trigger: { ...trigger, ...patch } }, invocation), null);
  }
  for (const patch of [
    { event_id: [data.event_id] },
    { event_id: invocation },
    { bucket_name: [data.bucket_name] },
  ]) {
    assert.equal(admitReceipt({ ...body, data: { ...data, ...patch } }, invocation), null);
  }
});

test('order effect rejects other orders, traversal and oversized UTF-8 keys', () => {
  const key = data.object_key;
  for (const object_key of [
    '../' + key,
    'a//' + key,
    '\u0000' + key,
    '语'.repeat(335) + '/' + key,
    key.replace(order.id, 'sale_2'),
    key.replace('.json', '.txt'),
    key.split('/').at(-1),
    [key],
  ]) {
    assert.equal(admitReceipt({ ...body, data: { ...data, object_key } }, invocation), null);
  }
});

test('order effect rejects a noncanonical or altered object snapshot', () => {
  const alternate = Buffer.from(
    JSON.stringify({ payload_sha256: order.payload_sha256, id: order.id }),
  );
  for (const patch of [
    { size: bytes.length + 1 },
    { size: String(bytes.length) },
    { sha256: order.payload_sha256 },
    { sha256: createHash('sha256').update(alternate).digest('hex') },
  ]) {
    assert.equal(admitReceipt({ ...body, data: { ...data, ...patch } }, invocation), null);
  }
});
