import assert from 'node:assert/strict';
import test from 'node:test';
import { placementNotice } from '../src/shared/placementNotice.ts';

const failure = {
  state: 'failed',
  error_code: 'compute_placement_unavailable',
  retryable: true,
};

test('placement feedback keeps a retry attached to the original operation', () => {
  assert.match(placementNotice(failure) ?? '', /重试原操作/);
  assert.match(placementNotice(failure, false) ?? '', /项目管理员/);
  assert.match(placementNotice({ ...failure, retryable: false }) ?? '', /项目管理员/);
});

test('a stale or unrelated status cannot claim a capacity shortage', () => {
  for (const state of ['queued', 'running', 'retry_wait', 'cancelled', 'succeeded']) {
    assert.equal(placementNotice({ ...failure, state }), undefined);
  }
  for (const code of ['compute_not_ready', 'qualification_job_failed', null]) {
    assert.equal(placementNotice({ ...failure, error_code: code }), undefined);
  }
});
