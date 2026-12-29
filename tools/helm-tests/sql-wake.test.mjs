import assert from 'node:assert/strict';
import {spawnSync} from 'node:child_process';
import test from 'node:test';

import {documents} from '../check-helm-rbac.mjs';

const wake = {
  enabled: true,
  serviceName: 'db-wake-peer',
  brokerPort: 17361,
  connectTimeoutSeconds: 73,
  adapterName: 'adapter-client.ci.invalid',
  adapterServiceAccount: 'site-route-adapter',
  brokerTLSSecret: 'dedicated-broker-tls',
  ticketKeySecret: 'dedicated-broker-key',
};

function profile() {
  return {
    fullnameOverride: 'sample-control',
    dsga: {
      createEnabled: true, runtimeCatalogSecret: 'runtime-catalog',
      suspensionEnabled: true, autoSuspensionEnabled: true,
    },
    sqlWake: {...wake},
  };
}

function render(values) {
  const result = spawnSync(process.env.HELM_BIN || 'helm', [
    'template', 'example-site', 'charts/neon-control-plane', '--namespace', 'example-customer',
    '--kube-version', process.env.NEON_HELM_KUBE_VERSION || '1.31.2',
    '-f', 'charts/neon-control-plane/ci/render-values.yaml', '-f', '-',
  ], {encoding: 'utf8', input: JSON.stringify(values), timeout: 30000});
  if (result.error) throw result.error;
  return result;
}

function resources(values) {
  const result = render(values);
  assert.equal(result.status, 0, result.stderr);
  return documents(result.stdout);
}

function isAPI(doc) {
  return doc.kind === 'Deployment' && doc.metadata.name === 'sample-control-api';
}

test('SQL wake remains off in an existing split or combined installation', () => {
  for (const enabled of [false, true]) {
    const defaults = resources({worker: {enabled}});
    assert.doesNotMatch(JSON.stringify(defaults), /SQL_WAKE|sql-wake|NEON_SQL_CONNECT_TIMEOUT_SECONDS/);
  }
});

test('SQL wake mounts credentials only on API and binds the same Adapter on Worker', () => {
  const disabled = profile();
  delete disabled.sqlWake;
  const baseline = resources(disabled);
  const docs = resources(profile());
  const broker = docs.find(o => o.kind === 'Service' && o.metadata.name === wake.serviceName);
  const api = docs.find(isAPI);
  assert.ok(broker && api);
  const isWorker = o => o.kind === 'Deployment' && o.metadata.name === 'sample-control-worker';
  const worker = structuredClone(docs.find(isWorker));
  const workerEnv = worker.spec.template.spec.containers.find(c => c.name === 'worker').env;
  const binding = workerEnv.findIndex(v => v.name === 'NEON_DSGA_ADAPTER_SERVICE_ACCOUNT');
  assert.ok(binding >= 0);
  assert.equal(workerEnv.splice(binding, 1)[0].value, wake.adapterServiceAccount);
  assert.deepEqual(worker, baseline.find(isWorker));
  const unaffected = o => !isWorker(o) && !isAPI(o) && o !== broker;
  assert.deepEqual(docs.filter(unaffected), baseline.filter(unaffected));
  assert.deepEqual(broker.spec, {
    type: 'ClusterIP', selector: api.spec.selector.matchLabels,
    ports: [{name: 'sql-wake', port: wake.brokerPort, targetPort: 'sql-wake', protocol: 'TCP'}],
  });
  const pod = api.spec.template.spec;
  const container = pod.containers.find(c => c.name === 'api');
  assert.deepEqual(container.ports.filter(p => p.name === 'sql-wake'), [
    {name: 'sql-wake', containerPort: wake.brokerPort, protocol: 'TCP'},
  ]);
  const env = Object.fromEntries(container.env.map(e => [e.name, e.value]));
  assert.equal(env.NEON_CONTROL_PROCESS_ROLE, 'api');
  assert.equal(env.NEON_DSGA_SQL_WAKE_ENABLED, 'true');
  assert.equal(env.NEON_DSGA_ADAPTER_SERVICE_ACCOUNT, wake.adapterServiceAccount);
  assert.equal(env.NEON_DSGA_AUTO_SUSPENSION_ENABLED, 'true');
  assert.equal(env.NEON_DSGA_SUSPENSION_ENABLED, 'true');
  assert.equal(env.NEON_SQL_WAKE_ADAPTER_NAME, wake.adapterName);
  assert.equal(env.NEON_SQL_WAKE_BROKER_PORT, String(wake.brokerPort));
  assert.equal(env.NEON_SQL_CONNECT_TIMEOUT_SECONDS, String(wake.connectTimeoutSeconds));
  assert.equal(container.env.filter(x => x.name === 'NEON_SQL_CONNECT_TIMEOUT_SECONDS').length, 1);
  for (const [name, secretName, files] of [
    ['sql-wake-tls', wake.brokerTLSSecret, {
      'tls.crt': 'NEON_SQL_WAKE_BROKER_CERT_FILE',
      'tls.key': 'NEON_SQL_WAKE_BROKER_KEY_FILE',
      'ca.crt': 'NEON_SQL_WAKE_BROKER_CA_FILE',
    }],
    ['sql-wake-ticket', wake.ticketKeySecret, {ticketKey: 'NEON_SQL_WAKE_TICKET_KEY_FILE'}],
  ]) {
    const volume = pod.volumes.find(v => v.name === name);
    const mount = container.volumeMounts.find(v => v.name === name);
    assert.equal(mount.readOnly, true);
    assert.deepEqual(volume.secret, {secretName, defaultMode: 288,
      items: Object.keys(files).map(key => ({key, path: key}))});
    for (const [path, variable] of Object.entries(files)) {
      assert.equal(env[variable], mount.mountPath + '/' + path);
    }
  }
});

test('SQL wake rejects incomplete or conflicting activation inputs', () => {
  for (const mutate of [
    p => { p.worker = {enabled: false}; },
    p => { p.api = {creationEnabled: false}; },
    p => { p.dsga.autoSuspensionEnabled = false; },
    p => { p.dsga.suspensionEnabled = false; },
    p => { p.dsga.runtimeCatalogSecret = ''; },
    p => { delete p.sqlWake.connectTimeoutSeconds; },
    p => { p.sqlWake.connectTimeoutSeconds = 151; },
    p => { p.sqlWake.connectTimeoutSeconds = 4; },
    p => { p.sqlWake.brokerPort = '17361'; },
    p => { p.sqlWake.brokerPort = 65536; },
    p => { p.sqlWake.brokerPort = 8788; },
    p => { p.sqlWake.serviceName = 'sample-control-api'; },
    p => { p.sqlWake.adapterName = '127.0.0.1'; },
    p => { p.sqlWake.adapterName = '*.ci.invalid'; },
    p => { p.sqlWake.ticketKeySecret = p.sqlWake.brokerTLSSecret; },
    p => { p.sqlWake.ticketKeySecret = p.dsga.runtimeCatalogSecret; },
    p => { p.api = {existingSecret: p.sqlWake.brokerTLSSecret}; },
    p => { p.imagePullSecrets = [{name: p.sqlWake.ticketKeySecret}]; },
    p => { delete p.sqlWake.ticketKeySecret; },
    p => { p.sqlWake.adapterServiceAccount = 'default'; },
    p => { p.sqlWake.adapterServiceAccount = 'sample-control-api'; },
    p => { p.sqlWake.ticketKey = 'inline-value-rejected'; },
  ]) {
    const values = profile();
    mutate(values);
    const result = render(values);
    assert.notEqual(result.status, 0, mutate.toString());
    assert.match(result.stderr, /sqlWake|dsga\.(autoSuspensionEnabled|createEnabled|suspensionEnabled)/i, result.stderr);
  }
});
