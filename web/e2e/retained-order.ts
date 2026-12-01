import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';

export type OrderFixture = {
  origin: string;
  org_id: string;
  project_id: string;
  branch_id: string;
  timeline_id: string;
  writer_id: string;
  order_id: string;
  subject: string;
  schema: string;
  sku: string;
  quantity: number;
  console_state: string;
  app_state?: string;
};
export const hash = (value: string) => createHash('sha256').update(value).digest('hex');

export function branchScope(
  f: Pick<
    OrderFixture,
    'origin' | 'org_id' | 'project_id' | 'branch_id' | 'timeline_id' | 'writer_id'
  >,
) {
  const origin = new URL(f.origin);
  assert(
    origin.protocol === 'https:' && f.origin === origin.origin,
    'Exact site HTTPS origin required',
  );
  assert(
    /^[a-zA-Z0-9_-]{1,120}$/.test(f.org_id) &&
      /^prj_[a-f0-9]{16}$/.test(f.project_id) &&
      /^br_[a-f0-9]{16}$/.test(f.branch_id) &&
      /^ep_[a-f0-9]{16}$/.test(f.writer_id) &&
      /^[a-f0-9]{32}$/.test(f.timeline_id),
    'Original organization, project, timeline and writer required',
  );
  return {
    org_id: f.org_id,
    project_id: f.project_id,
    branch_id: f.branch_id,
    timeline_sha256: hash(f.timeline_id),
    writer_id: f.writer_id,
  };
}

export function orderScope(f: OrderFixture) {
  const branch = branchScope(f);
  assert(
    typeof f.order_id === 'string' &&
      /^[a-zA-Z0-9_-]{1,120}$/.test(f.order_id) &&
      typeof f.schema === 'string' &&
      /^[a-z][a-z0-9_]{0,62}$/.test(f.schema) &&
      typeof f.subject === 'string' &&
      f.subject.length > 0 &&
      f.subject.length <= 256 &&
      typeof f.sku === 'string' &&
      /^[a-zA-Z0-9_-]{1,64}$/.test(f.sku) &&
      Number.isSafeInteger(f.quantity) &&
      f.quantity > 0 &&
      f.quantity <= 2147483647,
    'Invalid order identity or contents',
  );
  return { ...branch, order_id: f.order_id, schema: f.schema, subject_sha256: hash(f.subject) };
}

export function originalOrder(f: OrderFixture) {
  const checksum = hash(JSON.stringify([orderScope(f), f.sku, f.quantity]));
  return {
    id: f.order_id,
    owner_id: f.subject,
    sku: f.sku,
    quantity: f.quantity,
    payload_sha256: checksum,
  };
}
type Order = ReturnType<typeof originalOrder>;
type OrderAccess = {
  read: (phase: 'before_submission' | 'independent_readback') => Promise<unknown>;
  create: (value: Order) => Promise<'created' | 'duplicate'>;
};

export async function verifyOrder(mode: 'create' | 'readback', order: Order, api: OrderAccess) {
  function check(rows: unknown): boolean {
    assert(Array.isArray(rows) && rows.length <= 1, 'Expected at most one visible order');
    if (!rows.length) return false;
    const row = rows[0];
    assert(
      row && Object.entries(order).every(([k, v]) => row[k] === v),
      'Existing order differs from the original subject or contents',
    );
    return true;
  }
  const present = check(await api.read('before_submission'));
  if (!present && mode === 'readback')
    throw Error('Original order is absent in the authorized view');
  const action = present ? 'read_existing' : await api.create(order);
  assert(
    check(await api.read('independent_readback')),
    'Independent Data API read did not return the original order',
  );
  return action;
}
