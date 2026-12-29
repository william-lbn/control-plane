import assert from 'node:assert/strict';
import test from 'node:test';
import { recoveryNotice } from '../src/features/compute/recoveryNotice.ts';
import type { LifecycleCapability } from '../src/api';

const capability: LifecycleCapability = {
  min_idle_timeout_seconds: 30,
  max_idle_timeout_seconds: 600,
  default_idle_timeout_seconds: 60,
  step_seconds: 30,
  default_scale_to_zero: false,
  can_disable: false,
  enabled: false,
  reason: 'endpoint_not_active',
};

test('The recovery action is shown only for an explicitly resumable suspended instance', () => {
  const lifecycle_capability: LifecycleCapability = { ...capability, resume_mode: 'explicit' };
  const suspended = { state: 'suspended', observed_state: 'suspended', lifecycle_capability };
  assert.match(recoveryNotice(suspended, false, false).text, /“唤醒 Compute”/);
  assert.doesNotMatch(
    recoveryNotice({ ...suspended, state: 'active' }, false, false).text,
    /“唤醒 Compute”/,
  );
  assert.doesNotMatch(recoveryNotice(suspended, false, true).text, /“唤醒 Compute”/);
  assert.match(
    recoveryNotice({ state: 'suspended', observed_state: 'suspended' }, false, false).text,
    /尚未确认/,
  );
  assert.match(
    recoveryNotice({ ...suspended, state: 'active', observed_state: 'active' }, false, false).text,
    /手动唤醒/,
  );
});

test('A missing recovery path blocks a new resume while keeping an existing operation accessible', () => {
  const lifecycle_capability: LifecycleCapability = { ...capability, resume_mode: 'unavailable' };
  const target = { state: 'suspended', observed_state: 'suspended', lifecycle_capability };
  assert.equal(recoveryNotice(target, false, false).blockNewResume, true);
  assert.deepEqual(recoveryNotice(target, true, false), { blockNewResume: false, text: '' });
});
