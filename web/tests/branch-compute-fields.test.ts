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
    JSON.stringify(branchComputeFields('inline_optional', false, 'unused-test-password', bounds)),
  );
  assert.deepEqual(body, { create_endpoint: false });
});

test('branch with a Compute retains its previously selected fields', () => {
  const body = JSON.parse(
    JSON.stringify(branchComputeFields('inline_optional', true, 'test-password', bounds)),
  );
  assert.deepEqual(body, { create_endpoint: true, password: 'test-password', autoscaling: bounds });
});

test('a staged branch omits Writer credentials and limits even when the old selection requested them', () => {
  for (const mode of ['separate', 'unavailable', undefined] as const) {
    assert.deepEqual(branchComputeFields(mode, true, 'unused-test-password', bounds), {
      create_endpoint: false,
    });
  }
});
