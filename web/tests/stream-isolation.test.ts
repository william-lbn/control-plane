import assert from 'node:assert/strict';
import test from 'node:test';
import { afterSnapshot, issuedSubscriber, isolationScope } from '../e2e/stream-isolation.ts';
const binding = 'd'.repeat(64),
  branch = 'br_' + 'a'.repeat(16),
  other = 'br_' + 'b'.repeat(16);
const request = 'c'.repeat(32),
  grant = { binding_sha256: binding, other_branch_id: other, request_id: request };
test('stream isolation requires exactly one other branch and a bound intent', () => {
  assert.deepEqual(isolationScope(grant, binding, branch), { other, request });
  for (const invalid of [
    null,
    { ...grant, binding_sha256: '0'.repeat(64) },
    { ...grant, other_branch_id: branch },
    { ...grant, request_id: [] },
    { ...grant, token: 'extra' },
  ]) {
    assert.throws(() => isolationScope(invalid, binding, branch));
  }
});
test('stream isolation refuses missing, foreign or widened credentials', () => {
  const id = 'e'.repeat(24);
  const c = {
    id: 'bcr_' + id,
    project_id: 'project',
    branch_id: branch,
    name: request,
    scopes: ['realtime:subscribe'],
    state: 'active',
    branch_scope: 'self',
    generation: 1,
    expires_at: '2027-01-01T00:00:00Z',
  };
  const token = {
    credential: c,
    secret_available: true,
    api_token: 'ncb_' + id + '.' + 'a'.repeat(64),
  };
  const check = (t: unknown) => issuedSubscriber(t, 'project', branch, request);
  assert.equal(check(token).id, c.id);
  assert.throws(() => check({ ...token, secret_available: false }));
  for (const invalid of [
    { generation: 2 },
    { branch_scope: 'self_and_descendants' },
    { name: 'other' },
    { branch_id: other },
    { id: 'bcr_' + '1'.repeat(24) },
    { scopes: ['realtime:subscribe', 'storage:read'] },
  ]) {
    assert.throws(() => check({ ...token, credential: { ...c, ...invalid } }));
  }
});
test('stream isolation requires clean EOF with only complete comments', () => {
  const rest = afterSnapshot(': keepalive\r\n\r\n: kee');
  assert.equal(rest, ': kee');
  assert.equal(afterSnapshot(rest + 'palive\n\n', true), '');
  for (const invalid of [
    ': partial',
    'event: change\n\n',
    ': hello\ndata: []\n\n',
    'id: cursor',
    '\n\n',
  ])
    assert.throws(() => afterSnapshot(invalid, true));
});
