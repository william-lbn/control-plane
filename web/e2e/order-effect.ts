import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import type { DeliveryOrder, DeliveryScope } from './order-delivery';

export const effectSelect =
  'order_id,payload_sha256,invocation_id,event_id,trigger_id,bucket_name,object_key,object_sha256,object_size';

// Require the application user's row. HTTP success at the trigger boundary
// does not establish either a durable write or downstream visibility.
export function verifyEffect(
  rows: unknown,
  order: DeliveryOrder,
  scope: Pick<DeliveryScope, 'event_id' | 'trigger_id' | 'bucket' | 'object_key'>,
  dispatch: { invocation: string; event: string; status: number },
  file: { sha256: string; size: number },
) {
  const canonical = Buffer.from(
    JSON.stringify({ id: order.id, payload_sha256: order.payload_sha256 }),
  );
  const expected = {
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
  const keys = Object.keys(expected) as (keyof typeof expected)[];
  const suffix = order.id + '/' + order.payload_sha256 + '.json';
  assert(
    (scope.object_key === suffix || scope.object_key.endsWith('/' + suffix)) &&
      dispatch.event === scope.event_id &&
      (dispatch.status === 200 || dispatch.status === 201) &&
      canonical.length === file.size &&
      createHash('sha256').update(canonical).digest('hex') === file.sha256 &&
      Array.isArray(rows) &&
      rows.length === 1 &&
      rows[0] &&
      typeof rows[0] === 'object' &&
      Object.keys(rows[0]).length === keys.length &&
      keys.every((key) => Object.hasOwn(rows[0], key) && rows[0][key] === expected[key]),
    'Expected one application-visible receipt for the original object and invocation',
  );
  return { effect_sha256: createHash('sha256').update(JSON.stringify(expected)).digest('hex') };
}
