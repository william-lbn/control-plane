import assert from 'node:assert/strict';
import test from 'node:test';
import { originalOrder, verifyOrder } from '../e2e/retained-order.ts';

const fixture = {
  origin: 'https://console.example',
  org_id: 'org_test',
  project_id: 'prj_' + 'a'.repeat(16),
  branch_id: 'br_' + 'b'.repeat(16),
  timeline_id: 'c'.repeat(32),
  writer_id: 'ep_' + 'd'.repeat(16),
  order_id: 'order-17',
  subject: 'buyer-1',
  schema: 'c3_orders',
  sku: 'book',
  quantity: 2,
  console_state: 'private',
};
const order = originalOrder(fixture);
test('A lost commit response is reconciled by the original order across runs', async () => {
  let rows: (typeof order)[] = [],
    writes = 0;
  const api = {
    read: async () => rows,
    create: async (v: typeof order): Promise<'created'> => {
      writes++;
      rows = [v];
      throw Error('response lost');
    },
  };
  await assert.rejects(verifyOrder('create', order, api), /response lost/);
  assert.equal(await verifyOrder('create', order, api), 'read_existing');
  assert.equal(await verifyOrder('readback', order, api), 'read_existing');
  assert.equal(writes, 1);
});
test('An absent readback or an existing different order never writes', async () => {
  const api = {
    read: async (): Promise<unknown> => [],
    create: async (): Promise<'created'> => {
      throw Error('unexpected write');
    },
  };
  await assert.rejects(verifyOrder('readback', order, api), /absent/);
  await assert.rejects(
    verifyOrder('create', order, { ...api, read: async () => [{ ...order, quantity: 3 }] }),
    /differs/,
  );
  assert.notEqual(
    originalOrder({ ...fixture, timeline_id: 'e'.repeat(32) }).payload_sha256,
    order.payload_sha256,
  );
});
test('A concurrent insert returns the identical order through independent readback', async () => {
  let n = 0;
  assert.equal(
    await verifyOrder('create', order, {
      read: async () => (n++ ? [order] : []),
      create: async () => 'duplicate',
    }),
    'duplicate',
  );
  assert.equal(n, 2);
});
