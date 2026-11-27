import assert from 'node:assert/strict';
import { test } from 'node:test';
import { branchComputeFields } from '../src/features/projects/branchComputeFields.ts';

const bounds = {
  min_cpu_milli: 2000,
  max_cpu_milli: 2000,
  min_memory_mib: 7168,
  max_memory_mib: 8192,
};

test('storage-only branch omits compute fields after unchecking Compute', () => {
  const body = JSON.parse(
    JSON.stringify(branchComputeFields(false, 'unused-test-password', bounds)),
  );
  assert.deepEqual(body, { create_endpoint: false });
});

test('branch with a Compute retains its previously selected fields', () => {
  const body = JSON.parse(JSON.stringify(branchComputeFields(true, 'test-password', bounds)));
  assert.deepEqual(body, { create_endpoint: true, password: 'test-password', autoscaling: bounds });
});
