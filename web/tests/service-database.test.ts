import assert from 'node:assert/strict';
import test from 'node:test';
import { serviceDatabase } from '../src/shared/serviceDatabase.ts';

const writer = {
  project_id: 'one',
  branch_id: 'main',
  endpoint_type: 'read_write' as const,
  state: 'active',
  database_name: 'platform',
  connection_defaults: {
    mode: 'managed' as const,
    database: 'orders',
    role: 'merchant',
    version_token: 'v',
  },
};
const rows = [
  writer,
  { ...writer, endpoint_type: 'read_only' as const },
  { ...writer, project_id: 'two' },
  { ...writer, branch_id: 'dev', database_name: 'other', connection_defaults: undefined },
];

test('service database selects the current branch managed writer', () => {
  assert.equal(serviceDatabase(rows, 'one', 'main'), 'orders');
});
test('service database follows branch changes and platform names', () => {
  assert.equal(serviceDatabase(rows, 'one', 'dev'), 'other');
  assert.equal(serviceDatabase(rows, 'one', 'missing'), '');
});
test('service database never borrows another project or replica', () => {
  assert.equal(serviceDatabase(rows.slice(1), 'one', 'main'), '');
});
test('service database leaves an absent or ambiguous active writer unresolved', () => {
  assert.equal(serviceDatabase([{ ...writer, state: 'suspended' }], 'one', 'main'), '');
  assert.equal(serviceDatabase([writer, writer], 'one', 'main'), '');
});
test('service database keeps edits including deliberate clearing across polling', () => {
  assert.equal(serviceDatabase(rows, 'one', 'main', undefined, 'custom'), 'custom');
  assert.equal(serviceDatabase(rows, 'one', 'main', undefined, ''), '');
});
test('service database retains the immutable service binding across changes', () => {
  assert.equal(serviceDatabase(rows, 'one', 'main', 'pinned', 'custom'), 'pinned');
  assert.equal(serviceDatabase([], 'one', 'main', 'pinned'), 'pinned');
});
