import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { documents } from '../check-helm-rbac.mjs';

const chart = 'charts/neon-control-plane';
function render(...settings) {
  const args = ['template', '--kube-version', '1.31.2', 'test', chart, '-f', chart + '/ci/render-values.yaml'];
  for (const setting of settings) args.push('--set', setting);
  return documents(execFileSync('helm', args, { encoding: 'utf8', stdio: 'pipe' }));
}
function web(objects, kind) {
  return objects.find(o => o.kind === kind && o.metadata.name.endsWith('-web'));
}
test('Direct TLS serves the console and its API on one node port', () => {
  const objects = render('web.tlsSecret=site-console-v1', 'api.cookieSecure=true',
    'service.type=NodePort', 'service.port=443', 'service.nodePort=31001');
  const config = web(objects, 'ConfigMap').data['nginx.conf'];
  assert.deepEqual(config.match(/\blisten\s+[^;]+;/g), ['listen 8080 ssl;']);
  assert.match(config, /ssl_protocols TLSv1\.2 TLSv1\.3;/);
  assert.match(config, /ssl_certificate_key \/run\/neon-web-tls\/tls\.key;/);
  assert.match(config, /proxy_pass http:\/\/[^/\s;]+-api:8788/);
  const pod = web(objects, 'Deployment').spec.template.spec;
  assert.equal(pod.securityContext.fsGroup, 101);
  const container = pod.containers.find(c => c.name === 'web');
  assert.deepEqual(container.ports, [{ name: 'https', containerPort: 8080 }]);
  for (const name of ['startupProbe', 'readinessProbe', 'livenessProbe']) {
    assert.equal(container[name].httpGet.scheme, 'HTTPS');
    assert.equal(container[name].httpGet.port, 'https');
  }
  const volume = pod.volumes.find(v => v.name === 'web-tls').secret;
  assert.equal(volume.secretName, 'site-console-v1');
  assert.deepEqual(volume.items.map(item => item.key), ['tls.crt', 'tls.key']);
  assert.equal(Number(volume.defaultMode), 288);
  assert.ok(container.volumeMounts.some(v => v.name === 'web-tls' && v.readOnly));
  assert.deepEqual(web(objects, 'Service').spec.ports, [
    { name: 'https', port: 443, targetPort: 'https', nodePort: 31001 },
  ]);
});
test('Existing HTTP configuration remains usable with an upstream TLS terminator', () => {
  const objects = render();
  assert.deepEqual(web(objects, 'ConfigMap').data['nginx.conf'].match(/\blisten\s+[^;]+;/g), ['listen 8080;']);
  assert.equal(web(objects, 'Service').spec.ports[0].targetPort, 'http');
  assert.ok(!web(objects, 'Deployment').spec.template.spec.volumes.some(v => v.name === 'web-tls'));
});
test('Direct TLS rejects insecure cookies and an HTTP ingress upstream', () => {
  for (const [settings, error] of [
    [['api.cookieSecure=false'], /requires api.cookieSecure/],
    [['api.cookieSecure=true', 'ingress.enabled=true', 'ingress.host=console.example'], /Choose direct web TLS/],
  ]) {
    assert.throws(() => render('web.tlsSecret=site-console-v1', ...settings),
      failure => error.test(failure.stderr.toString()));
  }
});
