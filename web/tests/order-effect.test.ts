import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test from 'node:test';
import { beforeDelivery, changeReceipt, snapshotReceipt } from '../e2e/order-delivery.ts';
import { effectSelect, verifyEffect } from '../e2e/order-effect.ts';

const order = { id: 'sale_1', payload_sha256: 'c'.repeat(64) };
const scope = {
  event_id: 'soe_' + 'b'.repeat(32),
  trigger_id: 'ftr_' + 'a'.repeat(24),
  bucket: 'orders',
  object_key: 'in/' + order.id + '/' + order.payload_sha256 + '.json',
};
const dispatch = { invocation: 'fti_' + 'd'.repeat(64), event: scope.event_id, status: 201 };
const bytes = Buffer.from(JSON.stringify(order));
const file = { size: bytes.length, sha256: createHash('sha256').update(bytes).digest('hex') };
const row = {
  order_id: order.id,
  payload_sha256: order.payload_sha256,
  invocation_id: dispatch.invocation,
  event_id: scope.event_id,
  trigger_id: scope.trigger_id,
  bucket_name: scope.bucket,
  object_key: scope.object_key,
  object_sha256: file.sha256,
  object_size: file.size,
};
const check = (rows: unknown) => verifyEffect(rows, order, scope, dispatch, file);

test('order effect has a stable receipt on original and deduplicated success', () => {
  assert.equal(effectSelect, Object.keys(row).join(','));
  assert.match(check([row]).effect_sha256, /^[a-f0-9]{64}$/);
  assert.deepEqual(
    check([row]),
    verifyEffect([row], order, scope, { ...dispatch, status: 200 }, file),
  );
});

test('order effect requires a unique scoped result with no extra fields', () => {
  for (const rows of [null, [], row, [row, row], [{ ...row, debug: true }], [[row]]])
    assert.throws(() => check(rows));
});

test('order effect matches all nine original fields without coercion', () => {
  for (const key of Object.keys(row) as (keyof typeof row)[]) {
    assert.throws(() => check([{ ...row, [key]: [row[key]] }]));
    assert.throws(() => check([{ ...row, [key]: null }]));
  }
});

test('order effect rejects an unrelated file, event, handler status or key', () => {
  assert.throws(() => verifyEffect([row], order, scope, { ...dispatch, status: 202 }, file));
  assert.throws(() => verifyEffect([row], order, scope, { ...dispatch, event: 'other' }, file));
  assert.throws(() =>
    verifyEffect([{ ...row, object_size: file.size + 1 }], order, scope, dispatch, {
      ...file,
      size: file.size + 1,
    }),
  );
  const key = 'in/other.json';
  assert.throws(() =>
    verifyEffect(
      [{ ...row, object_key: key }],
      order,
      { ...scope, object_key: key },
      dispatch,
      file,
    ),
  );
});

test('order effect snapshot requires the same event and logical invocation', () => {
  const columns = ['event_id', 'id', 'payload_sha256', 'invocation_id'];
  const data = [dispatch.event, order.id, order.payload_sha256, dispatch.invocation];
  const frame = (cols: string[], values: string[]) =>
    'id: opaque\nevent: snapshot\ndata: ' + JSON.stringify({ columns: cols, rows: [values] });
  assert.match(
    snapshotReceipt(frame(columns, data), order, dispatch).cursor_sha256,
    /^[a-f0-9]{64}$/,
  );
  for (const invalid of [
    frame(columns.slice(1, 3), data.slice(1, 3)),
    frame(columns, ['other', ...data.slice(1)]),
    frame(columns, [...data.slice(0, 3), 'other']),
    frame([...columns.slice(0, 3), 'id'], data),
  ]) {
    assert.throws(() => snapshotReceipt(invalid, order, dispatch));
  }
});

const columns = ['event_id', 'id', 'payload_sha256', 'invocation_id'];
const fields = [dispatch.event, order.id, order.payload_sha256, dispatch.invocation];
function event(kind: string, cursor: string, rows: unknown[], cols = columns) {
  return (
    'id: ' + cursor + '\nevent: ' + kind + '\ndata: ' + JSON.stringify({ columns: cols, rows })
  );
}

test('order stream needs an empty delivery with all expected columns', () => {
  for (const frame of [
    event('snapshot', 'a', [fields]),
    event('snapshot', 'a', [], columns.slice(1)),
    event('snapshot', 'a', [], [columns[0], ...columns.slice(0, 3)]),
    event('change', 'a', []),
    event('snapshot', 'a\r', []),
  ])
    assert.throws(() => beforeDelivery(frame));
});

test('order stream links one resumed delivery without exporting cursors', () => {
  const start = beforeDelivery(event('snapshot', 'source-id', []));
  const result = changeReceipt(
    event('change', 'end-id', [fields]),
    order,
    dispatch,
    start.cursor_sha256,
  );
  assert.deepEqual(result, {
    before_sha256: createHash('sha256').update('source-id').digest('hex'),
    change_sha256: createHash('sha256').update('end-id').digest('hex'),
  });
});

test('order stream rejects a fresh snapshot, a heartbeat or an unchanged cursor', () => {
  const start = beforeDelivery(event('snapshot', 'source', []));
  for (const frame of [
    event('snapshot', 'next', [fields]),
    ': heartbeat',
    event('change', 'source', [fields]),
    event('change', 'next', [fields]) + '\nid: other',
  ])
    assert.throws(() => changeReceipt(frame, order, dispatch, start.cursor_sha256));
});

test('order stream rejects a different event, invocation or payload on resume', () => {
  const { cursor_sha256 } = beforeDelivery(event('snapshot', 'source', []));
  for (const i of fields.keys()) {
    const values = [...fields];
    values[i] += '-other';
    assert.throws(() =>
      changeReceipt(event('change', 'next', [values]), order, dispatch, cursor_sha256),
    );
  }
});
