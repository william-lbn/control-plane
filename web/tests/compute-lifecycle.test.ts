import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  availableLifecycleAction,
  runComputeLifecycle,
} from '../src/features/compute/lifecycleRequest.ts';
import type { ComputeLifecycleIntent } from '../src/features/compute/lifecycleRequest.ts';

function lifecycleIntent(
  action: ComputeLifecycleIntent['action'] = 'resume',
): ComputeLifecycleIntent {
  return {
    projectId: 'prj_123',
    endpointId: 'ep_123',
    action,
    version: 41,
    key: 'request-original',
  };
}

const originalOperation = {
  id: 'op_original',
  project_id: 'prj_123',
  resource_type: 'endpoint',
  resource_id: 'ep_123',
  action: 'resume_endpoint_dsga_v1',
  state: 'succeeded',
};

test('Compute shows explicit wake only for a durably suspended and absent NeonVM', () => {
  const active = { workload_kind: 'neonvm', state: 'active', observed_state: 'active' };
  const suspended = { ...active, state: 'suspended', observed_state: 'suspended' };
  assert.equal(availableLifecycleAction(active), 'suspend');
  assert.equal(availableLifecycleAction(suspended), 'resume');
  assert.equal(availableLifecycleAction({ ...active, observed_state: 'suspended' }), undefined);
  assert.equal(availableLifecycleAction({ ...suspended, observed_state: 'starting' }), undefined);
  assert.equal(availableLifecycleAction({ ...suspended, workload_kind: 'deployment' }), undefined);
  assert.equal(availableLifecycleAction(undefined), undefined);
});

test('lost mutation response preserves the original version and key for explicit resume replay', async () => {
  const intent = lifecycleIntent();
  const submissions: Record<string, string>[] = [];
  const reads: string[] = [];
  const options = {
    intent,
    signal: new AbortController().signal,
    async submit(headers: Record<string, string>) {
      submissions.push(headers);
      if (submissions.length === 1) throw new TypeError('response interrupted');
      return { operation: { ...originalOperation, state: 'queued' } };
    },
    async read(id: string) {
      reads.push(id);
      return originalOperation;
    },
    onValue() {},
  };
  await assert.rejects(runComputeLifecycle(options), /response interrupted/);
  assert.equal(intent.operationId, undefined);
  assert.deepEqual(reads, []);
  assert.equal((await runComputeLifecycle(options))?.state, 'succeeded');
  const original = { 'Idempotency-Key': 'request-original', 'If-Match': '"41"' };
  assert.deepEqual(submissions, [original, original]);
  assert.deepEqual(reads, ['op_original']);
  assert.equal(intent.operationId, 'op_original');
});

test('accepted legacy or DSGA suspension keeps the exact Operation through a later read', async () => {
  for (const action of ['suspend_endpoint', 'suspend_endpoint_dsga_v1']) {
    const intent = lifecycleIntent('suspend');
    const receipt = { ...originalOperation, action };
    let submissions = 0;
    let reads = 0;
    const options = {
      intent,
      signal: new AbortController().signal,
      async submit() {
        submissions++;
        return receipt;
      },
      async read(id: string) {
        assert.equal(id, 'op_original');
        if (++reads === 1)
          throw Object.assign(new Error('scope temporarily denied'), { status: 403 });
        return { operation: { ...receipt, state: 'cancelled' } };
      },
      onValue() {},
    };
    await assert.rejects(runComputeLifecycle(options), /scope temporarily denied/);
    assert.equal(intent.operationId, 'op_original');
    assert.equal((await runComputeLifecycle(options))?.state, 'cancelled');
    assert.equal(submissions, 1);
  }
});

test('a different project, Compute, action or Operation cannot yield lifecycle success', async () => {
  for (const mismatch of [
    { project_id: 'other_project' },
    { resource_id: 'other_endpoint' },
    { resource_type: 'branch' },
    { action: 'suspend_endpoint_dsga_v1' },
    { id: 'other_operation' },
  ]) {
    const intent = { ...lifecycleIntent(), operationId: 'op_original' };
    await assert.rejects(
      runComputeLifecycle({
        intent,
        submit: async () => assert.fail('accepted mutation must not be submitted again'),
        read: async () => ({ ...originalOperation, ...mismatch }),
        signal: new AbortController().signal,
        onValue: () => assert.fail('an unbound success must not be shown'),
      }),
      /原 Compute 请求不一致/,
    );
    assert.equal(intent.operationId, 'op_original');
  }
});
