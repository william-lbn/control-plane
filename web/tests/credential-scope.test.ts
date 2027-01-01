import assert from 'node:assert/strict';
import test from 'node:test';
import {
  credentialFields,
  includesInference,
} from '../src/features/credentials/credentialScope.ts';

test('credential scope separates subscriptions from model and storage access', () => {
  assert.equal(includesInference('realtime:subscribe'), false);
  assert.deepEqual(credentialFields('realtime:subscribe', 'one,two'), {
    scopes: ['realtime:subscribe'],
    allowed_models: [],
  });
});

test('credential scope excludes stale model input on either storage scope', () => {
  for (const scope of ['storage:read', 'storage:write']) {
    assert.deepEqual(credentialFields(scope, 'one,two'), { scopes: [scope], allowed_models: [] });
  }
  assert.throws(() => credentialFields('realtime:write', ''));
});

test('credential scope preserves explicit model limits on inference capabilities', () => {
  for (const cap of ['ai_gateway:invoke', 'combined']) {
    assert.equal(includesInference(cap), true);
    assert.deepEqual(credentialFields(cap, ' a, ,b ,'), {
      scopes: cap === 'combined' ? ['ai_gateway:invoke', 'storage:write'] : ['ai_gateway:invoke'],
      allowed_models: ['a', 'b'],
    });
  }
});
