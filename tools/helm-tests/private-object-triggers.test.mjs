import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import test from 'node:test';
import { documents } from '../check-helm-rbac.mjs';

const values = [
  'objectStorage.enabled=true', 'objectStorage.existingSecret=storage',
  'functions.enabled=true', 'functions.existingConfigSecret=common',
  'functions.existingIssuerSecret=issuer', 'functions.proxyCASecret=proxy-ca',
  'functions.objectEvents.enabled=true', 'functions.objectEvents.privateOnly=true',
];
function render(extra = []) {
  return documents(execFileSync('helm', [
    'template', '--kube-version', '1.31.2', 'test', 'charts/neon-control-plane',
    '--namespace', 'neon', '-f', 'charts/neon-control-plane/ci/render-values.yaml',
    ...[...values, ...extra].flatMap(value => ['--set', value]),
  ], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }));
}
test('private object trigger projects no public Functions listener or service', () => {
  const objects = render();
  for (const name of ['api', 'worker']) {
    const service = objects.find(o => o.kind === 'Deployment'
      && o.spec.template.metadata.labels['app.kubernetes.io/component'] === name);
    const container = service.spec.template.spec.containers[0];
    const env = Object.fromEntries(container.env.map(e => [e.name, e.value]));
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_ENABLED, 'true');
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY, 'true');
    assert.equal(env.NEON_FUNCTION_SCHEDULES_ENABLED, 'false');
    assert.equal(env.NEON_FUNCTIONS_PUBLIC_ORIGIN, undefined);
    assert.equal(env.NEON_FUNCTIONS_PUBLIC_BIND, undefined);
    assert.ok(!container.ports?.some(p => p.containerPort === 8792));
  }
  assert.ok(!objects.some(o => o.kind === 'Service' && o.metadata.name.endsWith('-functions-http')));
});
test('private trigger mode cannot imply public access or replace missing platform inputs', () => {
  for (const key of ['functions.publicHTTP.enabled=true','functions.publicHTTP.origin=https://other.example',
    'objectStorage.enabled=false','functions.schedules.enabled=true','functions.edge.enabled=true',
    'worker.enabled=false','functions.enabled=false','functions.objectEvents.privateOnly=false']) {
    assert.throws(() => render([key]));
  }
});

test('disabling dispatch preserves private capture on API and Worker', () => {
  const services = render(['functions.objectEvents.enabled=false'])
    .filter(o => o.kind === 'Deployment'
      && ['api', 'worker'].includes(o.spec.template.metadata.labels['app.kubernetes.io/component']));
  assert.equal(services.length, 2);
  for (const service of services) {
    const env = Object.fromEntries(service.spec.template.spec.containers[0].env.map(e => [e.name, e.value]));
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_ENABLED, 'false');
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY, 'true');
    assert.equal(env.NEON_FUNCTIONS_PUBLIC_ORIGIN, undefined);
  }
});

test('private delivery and SQL wake share the release identity on the default cluster domain', () => {
  const objects = render([
    'dsga.createEnabled=true', 'dsga.suspensionEnabled=true', 'dsga.autoSuspensionEnabled=true',
    'dsga.runtimeCatalogSecret=catalog', 'sqlWake.enabled=true', 'sqlWake.serviceName=internal-broker',
    'sqlWake.brokerPort=16045', 'sqlWake.connectTimeoutSeconds=51',
    'sqlWake.adapterServiceAccount=tenant-route-reader', 'sqlWake.adapterName=adapter-client.neon.svc',
    'sqlWake.brokerTLSSecret=broker-certificate', 'sqlWake.ticketKeySecret=ticket-key',
  ]);
  for (const role of ['api', 'worker']) {
    const deployment = objects.find(o => o.kind === 'Deployment'
      && o.spec.template.metadata.labels['app.kubernetes.io/component'] === role);
    const container = deployment.spec.template.spec.containers.find(c => c.name === role);
    const names = container.env.filter(v => v.name === 'NEON_DSGA_ADAPTER_SERVICE_ACCOUNT');
    assert.deepEqual(names, [{name: 'NEON_DSGA_ADAPTER_SERVICE_ACCOUNT', value: 'tenant-route-reader'}]);
    const env = Object.fromEntries(container.env.map(e => [e.name, e.value]));
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_PRIVATE_ONLY, 'true');
    assert.equal(env.NEON_FUNCTION_OBJECT_EVENTS_ENABLED, 'true');
    assert.equal(env.NEON_FUNCTION_SCHEDULES_ENABLED, 'false');
    assert.equal(env.NEON_DSGA_SQL_WAKE_ENABLED, role === 'api' ? 'true' : undefined);
    assert.equal(env.NEON_FUNCTIONS_PUBLIC_ORIGIN, undefined);
    assert.equal(env.NEON_FUNCTIONS_PUBLIC_BIND, undefined);
    assert.ok(!container.ports?.some(p => p.containerPort === 8792));
  }
  assert.equal(objects.filter(o => o.kind === 'Service' && o.metadata.name === 'internal-broker').length, 1);
  assert.ok(!objects.some(o => o.kind === 'Service' && o.metadata.name.endsWith('-functions-http')));
});
