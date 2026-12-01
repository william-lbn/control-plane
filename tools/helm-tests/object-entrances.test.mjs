import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { documents } from '../check-helm-rbac.mjs';

const chart = 'charts/neon-control-plane';
const base = {
  web: { tlsSecret: 'site-console-v1' }, api: { cookieSecure: true },
  service: { type: 'NodePort', port: 443, nodePort: 31101 },
  backendCredentials: { enabled: true, existingSecret: 'tenant-keyring' },
  objectStorage: { enabled: true, existingSecret: 'product-store',
    s3: { enabled: true, origin: 'https://10.2.3.4:31102', serviceType: 'ClusterIP' } },
  objectEntrances: { consoleOrigin: 'https://10.2.3.4:31101',
    s3: { origin: 'https://10.2.3.4:31102', nodePort: 31102, tlsSecret: 'site-s3' },
    minioConsole: { origin: 'https://ops.site.internal:31103', nodePort: 31103,
      tlsSecret: 'site-ops', sourceCIDRs: ['10.42.0.0/16'], nodeName: 'ops-serving-node' } },
};
function render(values) {
  const args = ['template', 'test', chart, '-f', chart + '/ci/render-values.yaml', '-f', '-'];
  return documents(execFileSync('helm', args, { input: JSON.stringify(values), encoding: 'utf8', stdio: 'pipe' }));
}
function find(docs, kind, suffix) {
  return docs.find(d => d.kind === kind && d.metadata.name.endsWith(suffix));
}
test('Dedicated S3 TLS listener preserves the original request target and signed Host', () => {
  const docs = render(base);
  const conf = find(docs, 'ConfigMap', '-s3-https').data['nginx.conf'];
  assert.match(conf, /proxy_pass http:\/\/[^/;]+-s3:8793;/);
  assert.match(conf, /proxy_set_header Host \$http_host;/);
  for (const directive of ['proxy_request_buffering off;', 'proxy_buffering off;', 'proxy_next_upstream off;',
    'proxy_cache off;', 'proxy_set_header Cookie "";', 'proxy_hide_header Set-Cookie;', 'error_log /dev/null;']) {
    assert.ok(conf.includes(directive), directive);
  }
  assert.doesNotMatch(conf, /(?:rewrite |\$request_uri|\$args|\$request_body|\$http_authorization|9000)/);
  assert.equal(find(docs, 'Service', '-s3').spec.type, 'ClusterIP');
  assert.equal(find(docs, 'Service', '-s3-https').spec.ports[0].nodePort, 31102);
  const alternate = structuredClone(base);
  Object.assign(alternate.objectStorage.s3, { apiListenerEnabled: false, gatewayService: 'storage-gateway' });
  const standalone = find(render(alternate), 'ConfigMap', '-s3-https').data['nginx.conf'];
  assert.match(standalone, /proxy_pass http:\/\/storage-gateway:8793;/);
});
test('MinIO preserves its browser protocols on a bounded source-preserving ingress', () => {
  const docs = render(base);
  const conf = find(docs, 'ConfigMap', '-minio-console-https').data['nginx.conf'];
  for (const directive of ['proxy_pass http://minio:9001;', 'allow 10.42.0.0/16;', 'deny all;',
    'proxy_set_header Upgrade $http_upgrade;', 'proxy_set_header Connection $ws_connection;',
    'if ($http_host != "ops.site.internal:31103")', '"https://ops.site.internal:31103" 1;']) {
    assert.ok(conf.includes(directive), directive);
  }
  assert.doesNotMatch(conf, /proxy_set_header Cookie|proxy_hide_header Set-Cookie|9000/);
  assert.equal(find(docs, 'Service', '-minio-console-https').spec.externalTrafficPolicy, 'Local');
  const pod = find(docs, 'Deployment', '-minio-console-https').spec.template.spec;
  assert.equal(pod.nodeSelector['kubernetes.io/hostname'], 'ops-serving-node');
  assert.equal(pod.volumes.find(v => v.name === 'tls').secret.secretName, 'site-ops');
  const web = find(docs, 'Deployment', '-web').spec.template.spec.containers[0];
  assert.deepEqual(web.readinessProbe.httpGet.httpHeaders, [{ name: 'Host', value: '10.2.3.4:31101' }]);
});
test('Entrances are absent by default and invalid bindings fail to render', () => {
  assert.equal(find(render({}), 'Service', '-minio-console-https'), undefined);
  for (const mutate of [
    v => { v.objectEntrances.minioConsole.origin = 'https://10.2.3.4:31103'; },
    v => { v.objectEntrances.s3.nodePort = 31101; },
    v => { v.objectStorage.s3.serviceType = 'NodePort'; },
    v => { v.objectEntrances.minioConsole.sourceCIDRs = ['0.0.0.0/0']; },
    v => { v.objectEntrances.s3.origin = 'https://unexpected:31102'; },
  ]) {
    const values = structuredClone(base);
    mutate(values);
    assert.throws(() => render(values));
  }
});
