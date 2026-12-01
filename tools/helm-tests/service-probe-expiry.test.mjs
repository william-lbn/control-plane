import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { documents } from '../check-helm-rbac.mjs';

const chart = 'charts/neon-control-plane';
const variable = 'NEON_SERVICE_PROBE_STALE_AFTER_SECONDS';
function render(...args) {
  return documents(execFileSync('helm', ['template', 'test', chart, '--kube-version', '1.31.2',
    '-f', chart + '/ci/render-values.yaml', '--set', 'worker.enabled=true', ...args],
  { encoding: 'utf8', stdio: 'pipe' }));
}
function threshold(objects, component) {
  const deployment = objects.find(o => o.kind === 'Deployment' && o.metadata.name.endsWith('-' + component));
  return deployment.spec.template.spec.containers[0].env.find(e => e.name === variable);
}
test('The read API uses the Worker default unless the site supplies a threshold', () => {
  assert.equal(threshold(render(), 'api'), undefined);
  const site = render('--set', 'api.serviceProbeStaleAfterSeconds=300');
  assert.deepEqual(threshold(site, 'api'), { name: variable, value: '300' });
  assert.equal(threshold(site, 'worker'), undefined);
  for (const value of ['0', '-3', '2.5', '2147483648', 'invalid']) {
    assert.throws(() => render('--set', 'api.serviceProbeStaleAfterSeconds=' + value),
      error => error.stderr.toString().includes('serviceProbeStaleAfterSeconds'));
  }
});
