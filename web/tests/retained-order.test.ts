import assert from 'node:assert/strict';
import test from 'node:test';
import {
  orderBinding,
  originalOrder,
  resolveOrderMode,
  verifyOrder,
} from '../e2e/retained-order.ts';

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
const issuer = fixture.origin + '/auth/v1/' + fixture.branch_id;
const stable = {
  binding: orderBinding(fixture, 17, issuer, 1, 2).binding_sha256,
  currentBinding: async () => orderBinding(fixture, 17, issuer, 1, 2).binding_sha256,
};
test('A lost commit response is reconciled by the original order across runs', async () => {
  let rows: (typeof order)[] = [],
    writes = 0;
  const api = {
    ...stable,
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
    ...stable,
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
      ...stable,
      read: async () => (n++ ? [order] : []),
      create: async () => 'duplicate',
    }),
    'duplicate',
  );
  assert.equal(n, 2);
});

test('Evidence distinguishes sites, project versions, service generations and order scopes', () => {
  const base = orderBinding(fixture, 17, issuer, 1, 2);
  const otherSite = { ...fixture, origin: 'https://other.example' };
  assert.equal(base.order_sha256, order.payload_sha256);
  assert.equal(originalOrder(otherSite).payload_sha256, order.payload_sha256);
  for (const change of [
    { origin: otherSite.origin },
    { org_id: 'another' },
    { project_id: 'prj_' + 'e'.repeat(16) },
    { branch_id: 'br_' + 'e'.repeat(16) },
    { timeline_id: 'e'.repeat(32) },
    { writer_id: 'ep_' + 'e'.repeat(16) },
    { order_id: 'order-18' },
    { quantity: 3 },
  ]) {
    const other = orderBinding({ ...fixture, ...change }, 17, issuer, 1, 2);
    assert.notEqual(base.binding_sha256, other.binding_sha256);
  }
  for (const other of [
    orderBinding(fixture, 18, issuer, 1, 2),
    orderBinding(fixture, 17, issuer + '/other', 1, 2),
    orderBinding(fixture, 17, issuer, 2, 2),
    orderBinding(fixture, 17, issuer, 1, 3),
  ]) {
    assert.notEqual(base.binding_sha256, other.binding_sha256);
  }
  const previous = { ...fixture, expected_binding_sha256: base.binding_sha256 };
  assert.deepEqual(orderBinding(previous, 17, issuer, 1, 2), base);
  assert.throws(() => orderBinding({ ...previous, quantity: 4 }, 17, issuer, 1, 2));
  assert.throws(() => orderBinding(previous, 18, issuer, 1, 2));
  assert.throws(() => orderBinding(previous, 17, issuer, 2, 2));
  assert.throws(() => orderBinding(fixture, 17, '', 1, 2));
  assert.throws(() => orderBinding(fixture, NaN, issuer, 1, 2));
  assert.throws(() => orderBinding(fixture, 17, issuer, 0, 2));
  assert.throws(() => orderBinding(fixture, 17, issuer, 1, 0));
});

test('A changed or unavailable binding after a negative GET prevents the POST', async () => {
  const changed = orderBinding(fixture, 17, issuer, 1, 3).binding_sha256;
  const otherWriter = orderBinding(
    { ...fixture, writer_id: 'ep_' + 'e'.repeat(16) },
    17,
    issuer,
    1,
    2,
  ).binding_sha256;
  for (const current of [changed, otherWriter, undefined]) {
    const trace: string[] = [];
    await assert.rejects(
      verifyOrder('create', order, {
        binding: stable.binding,
        currentBinding: async () => {
          trace.push('refresh');
          if (current === undefined) throw Error('Unavailable scope');
          return current;
        },
        read: async (phase) => {
          trace.push(phase);
          return [];
        },
        create: async () => {
          trace.push('POST');
          return 'created';
        },
      }),
      current === undefined ? /Unavailable scope/ : /scope changed/,
    );
    assert.deepEqual(trace, ['before_submission', 'refresh']);
  }
});

test('A stable order has one POST between the two scope checks', async () => {
  const trace: string[] = [];
  const action = await verifyOrder('create', order, {
    binding: stable.binding,
    currentBinding: async () => {
      trace.push('refresh');
      return stable.binding;
    },
    read: async (phase) => {
      trace.push(phase);
      return phase === 'before_submission' ? [] : [order];
    },
    create: async () => {
      trace.push('POST');
      return 'created';
    },
  });
  assert.equal(action, 'created');
  assert.deepEqual(trace, [
    'before_submission',
    'refresh',
    'POST',
    'independent_readback',
    'refresh',
  ]);
});

test('A late scope change cannot confirm a submission and never repeats it', async () => {
  const switched = orderBinding(fixture, 18, issuer, 1, 2).binding_sha256;
  for (const present of [true, false]) {
    let writes = 0;
    await assert.rejects(
      verifyOrder(present ? 'readback' : 'create', order, {
        binding: stable.binding,
        currentBinding: async () => (present || writes ? switched : stable.binding),
        read: async () => (present || writes ? [order] : []),
        create: async () => {
          writes++;
          return 'created';
        },
      }),
      /scope changed/,
    );
    assert.equal(writes, present ? 0 : 1);
  }
});

test('Original branch identifiers must be strings in the private JSON fixture', () => {
  for (const key of ['org_id', 'project_id', 'branch_id', 'timeline_id', 'writer_id'] as const) {
    for (const value of [undefined, null, 42, [fixture[key]]]) {
      assert.throws(() => originalOrder({ ...fixture, [key]: value }), /Original organization/);
    }
  }
});

test('A retry cannot issue a second POST when an interrupted order is invisible', async () => {
  let writes = 0;
  const api = {
    ...stable,
    read: async () => [],
    create: async (): Promise<'created'> => {
      writes++;
      throw Error('response lost');
    },
  };
  async function run(retry: number, repeatEachIndex: number) {
    const mode = resolveOrderMode('create', { retry, repeatEachIndex }, undefined);
    assert(mode !== 'observe');
    return verifyOrder(mode, order, api);
  }
  await assert.rejects(run(0, 0), /response lost/);
  await assert.rejects(run(1, 0), /automatic repeat/);
  await assert.rejects(run(0, 1), /automatic repeat/);
  assert.equal(writes, 1);
});

test('A supplied receipt only permits independent readback after an empty GET', async () => {
  const first = { retry: 0, repeatEachIndex: 0 };
  const mode = resolveOrderMode('create', first, stable.binding);
  assert(mode === 'readback');
  let writes = 0;
  await assert.rejects(
    verifyOrder(mode, order, {
      ...stable,
      read: async () => [],
      create: async () => {
        writes++;
        return 'created';
      },
    }),
    /absent/,
  );
  assert.equal(writes, 0);
});

test('A retry with the prior receipt can reconcile an existing original order', async () => {
  const retry = { retry: 1, repeatEachIndex: 0 };
  const retained = { ...fixture, expected_binding_sha256: stable.binding };
  const mode = resolveOrderMode('create', retry, retained.expected_binding_sha256);
  assert(mode === 'readback');
  assert.equal(orderBinding(retained, 17, issuer, 1, 2).binding_sha256, stable.binding);
  assert.throws(() => orderBinding(retained, 17, issuer, 1, 3), /different order or deployment/);
  const phases: string[] = [];
  const action = await verifyOrder(mode, order, {
    ...stable,
    read: async (phase) => {
      phases.push(phase);
      return [order];
    },
    create: async () => {
      throw Error('unexpected submission');
    },
  });
  assert.equal(action, 'read_existing');
  assert.deepEqual(phases, ['before_submission', 'independent_readback']);
});

test('Read-only modes remain read-only and unknown modes stop before submission', () => {
  const retry = { retry: 1, repeatEachIndex: 1 };
  assert.equal(resolveOrderMode('observe', retry, undefined), 'observe');
  assert.equal(resolveOrderMode('readback', retry, undefined), 'readback');
  assert.throws(() => resolveOrderMode('invalid', retry, stable.binding), /Unsupported/);
});
