import { test } from 'node:test';
import assert from 'node:assert/strict';
import {
  checkedSizingOperation,
  confirmedSizing,
  editStorageKey,
  readSizingEdit,
  savedBounds,
} from '../src/features/compute/sizingEdit.ts';

// Pure field checks. These integers exercise ordering and identity only;
// there is no site, simulated allocator, network client or chosen test tier.
const scope = { actor: 'editor', project: 'one', endpoint: 'compute' };
const keys = ['min_cpu_milli', 'max_cpu_milli', 'min_memory_mib', 'max_memory_mib'] as const;
const before = { min_cpu_milli: 1, max_cpu_milli: 2, min_memory_mib: 3, max_memory_mib: 4 };
const after = { ...before, max_memory_mib: before.min_memory_mib };
const request = { before, after, version: 9, key: 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa' };
const operation = 'op_' + 'a'.repeat(24);

test('incomplete or reversed endpoint bounds do not produce a fallback size', () => {
  assert.deepEqual(savedBounds({ ...before, ignored: true }), before);
  for (const field of keys) {
    for (const value of [null, undefined, -1, 0, 1.2, NaN, Infinity, '1'])
      assert.equal(savedBounds({ ...before, [field]: value }), undefined);
  }
  assert.equal(savedBounds({ ...before, max_cpu_milli: before.min_cpu_milli - 1 }), undefined);
  assert.equal(savedBounds({ ...before, min_memory_mib: before.max_memory_mib + 1 }), undefined);
});

test('a pending edit is scoped to the original account, project and endpoint', () => {
  const raw = JSON.stringify({ ...scope, ...request, operation, after: { ...after, extra: true } });
  assert.deepEqual(readSizingEdit(raw, scope), { ...request, operation });
  for (const field of ['actor', 'project', 'endpoint'] as const) {
    const other = { ...scope, [field]: scope[field] + '-other' };
    assert.notEqual(editStorageKey(scope), editStorageKey(other));
    assert.throws(() => readSizingEdit(raw, other));
  }
  for (const invalid of [{ operation: '../other' }, { key: '' }, { version: 0 }, { after: before }])
    assert.throws(() =>
      readSizingEdit(JSON.stringify({ ...scope, ...request, ...invalid }), scope),
    );
});

test('an operation cannot be substituted across edit requests or resource scopes', () => {
  const fields = {
    id: operation,
    actor_id: scope.actor,
    project_id: scope.project,
    resource_id: scope.endpoint,
    resource_type: 'endpoint',
    action: 'update_endpoint',
  };
  assert.equal(checkedSizingOperation(fields, scope, request).id, operation);
  for (const key of Object.keys(fields))
    assert.throws(() =>
      checkedSizingOperation({ ...fields, [key]: 'other' }, scope, { ...request, operation }),
    );
  assert.throws(() =>
    checkedSizingOperation(fields, scope, { ...request, operation: 'op_' + 'b'.repeat(24) }),
  );
});

test('readback requires the original endpoint, a newer version and every requested bound', () => {
  const row = {
    ...after,
    project_id: scope.project,
    id: scope.endpoint,
    version: request.version + 1,
  };
  assert.equal(confirmedSizing(row, scope, request), true);
  for (const field of keys)
    assert.equal(confirmedSizing({ ...row, [field]: row[field] + 1 }, scope, request), false);
  for (const invalid of [{ id: 'other' }, { project_id: 'other' }, { version: request.version }])
    assert.equal(confirmedSizing({ ...row, ...invalid }, scope, request), false);
});
