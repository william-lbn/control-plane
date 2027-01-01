import assert from 'node:assert/strict';
import test from 'node:test';
import {
  dispatchReceipt,
  receiptObject,
  snapshotReceipt,
  validateScope,
} from '../e2e/order-delivery.ts';

const order = { id: 'order-one', payload_sha256: 'a'.repeat(64) };
const binding = 'b'.repeat(64);
const scope = {
  binding_sha256: binding,
  bucket: 'orders',
  object_key: 'receipts/one.json',
  trigger_id: 'ftr_' + 'a'.repeat(24),
  trigger_version: '7',
  storage_generation: 9,
  function_slug: 'dispatch',
  event_id: 'soe_' + 'c'.repeat(32),
  source_id: 'rts_' + 'd'.repeat(24),
  query_id: 'rtq_' + 'e'.repeat(24),
  query_name: 'order',
};
const bytes = Buffer.from(JSON.stringify(order));
const file = receiptObject(bytes, order);
const invocation = {
  id: 'fti_' + 'f'.repeat(64),
  logical_invocation_id: 'fti_' + 'f'.repeat(64),
  parent_invocation_id: null,
  type: 'storage_object_created',
  trigger_id: scope.trigger_id,
  trigger_version_token: scope.trigger_version,
  object_event_id: scope.event_id,
  object: { ...file, bucket_name: scope.bucket, object_key: scope.object_key },
  state: 'succeeded',
  application_status: 201,
  attempts: 2,
};

test('the original order binding, event and service identifiers are required', () => {
  validateScope(scope, binding);
  for (const change of [
    { binding_sha256: order.payload_sha256 },
    { query_name: '../other' },
    { object_key: 'receipts/../other' },
    { source_id: scope.query_id },
    { event_id: '' },
    { trigger_version: '0' },
    { storage_generation: 0 },
  ]) {
    assert.throws(() => validateScope({ ...scope, ...change }, binding));
  }
});

test('the stored receipt must refer to the exact order and contain no customer fields', () => {
  for (const change of [{ id: 'another' }, { payload_sha256: binding }, { owner_id: 'extra' }]) {
    assert.throws(() => receiptObject(Buffer.from(JSON.stringify({ ...order, ...change })), order));
  }
});

test('the admitted event identifies the original storage bytes even across attempts', () => {
  const accepted = dispatchReceipt(invocation, scope, file);
  assert.equal(accepted.attempts, 2);
  assert.equal(accepted.invocation, invocation.id);
  const different = receiptObject(Buffer.concat([bytes, Buffer.from('\n')]), order);
  assert.throws(() => dispatchReceipt(invocation, scope, different));
  assert.throws(() => dispatchReceipt(invocation, scope, { ...file, sha256: binding }));
});

test('a different trigger, event, redrive or failed application cannot substitute', () => {
  for (const patch of [
    { trigger_version_token: '8' },
    { trigger_id: 'ftr_' + 'b'.repeat(24) },
    { parent_invocation_id: invocation.id },
    { object_event_id: 'soe_' + 'f'.repeat(32) },
    { logical_invocation_id: 'fti_' + 'a'.repeat(64) },
    { object: { ...invocation.object, object_key: 'other' } },
    { application_status: 500 },
    { attempts: 0 },
    { state: 'outcome_unknown' },
  ]) {
    assert.throws(() => dispatchReceipt({ ...invocation, ...patch }, scope, file));
  }
});

test('a named query must return exactly the retained order, independent of column order', () => {
  const columns = ['payload_sha256', 'id'];
  const row = [order.payload_sha256, order.id];
  const data = JSON.stringify({ columns, rows: [row] });
  const event = 'id: receipt\nevent: snapshot\ndata: ' + data;
  assert.match(snapshotReceipt(event, order).cursor_sha256, /^[a-f0-9]{64}$/);
  for (const invalid of [
    ': keepalive',
    event.replace('snapshot', 'change'),
    event.replace('id: receipt', 'id: '),
    event.replace(order.id, 'another'),
    event.replace(order.payload_sha256, binding),
    event.replace('payload_sha256', 'id'),
    event.replace(data, JSON.stringify({ columns, rows: [row, row] })),
  ]) {
    assert.throws(() => snapshotReceipt(invalid, order));
  }
});

const failed = { ...invocation, state: 'failed', application_status: 409 };
const accepted = 'fti_' + '1'.repeat(64);
const child = { ...invocation, parent_invocation_id: invocation.id, id: accepted, attempts: 1 };

test('order redrive retains logical identity and successful child attempt', () => {
  for (const state of ['failed', 'outcome_unknown']) {
    const original = { ...failed, state };
    const result = dispatchReceipt(original, scope, file, { accepted, child });
    assert.equal(result.invocation, original.id);
    assert.equal(result.attempts, 1);
    assert.equal(result.status, 201);
    assert.throws(() => dispatchReceipt(original, scope, file));
    assert.throws(() => dispatchReceipt(child, scope, file));
  }
});

test('order redrive requires the accepted delivery and immutable parent', () => {
  const other = 'fti_' + '2'.repeat(64);
  for (const patch of [
    { id: other },
    { logical_invocation_id: other },
    { parent_invocation_id: other },
    { parent_invocation_id: null },
  ]) {
    const evidence = { accepted, child: { ...child, ...patch } };
    assert.throws(() => dispatchReceipt(failed, scope, file, evidence));
  }
  const same = { accepted: failed.id, child: { ...child, id: failed.id } };
  assert.throws(() => dispatchReceipt(failed, scope, file, same));
});

test('order redrive requires the original trigger and object on both records', () => {
  for (const patch of [
    { trigger_version_token: '8' },
    { object_event_id: 'soe_' + 'a'.repeat(32) },
    { object: { ...child.object, size: file.size + 1 } },
  ]) {
    const evidence = { accepted, child: { ...child, ...patch } };
    assert.throws(() => dispatchReceipt(failed, scope, file, evidence));
    const original = { ...failed, ...patch };
    assert.throws(() => dispatchReceipt(original, scope, file, { accepted, child }));
  }
});

test('order redrive cannot replace a successful or pending delivery', () => {
  for (const state of ['succeeded', 'dispatching', 'skipped', 'queued']) {
    const original = { ...invocation, state };
    assert.throws(() => dispatchReceipt(original, scope, file, { accepted, child }));
  }
  for (const patch of [{ attempts: 0 }, { state: 'failed' }, { application_status: 429 }]) {
    const evidence = { accepted, child: { ...child, ...patch } };
    assert.throws(() => dispatchReceipt(failed, scope, file, evidence));
  }
});
