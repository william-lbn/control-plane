import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { checkLayout, fullInputs, pinnedImage } from '../../../tools/functions-build-inputs.mjs';

const read = (name) => JSON.parse(readFileSync(new URL('../../../containers/' + name, import.meta.url)));
const lock = read('functions.lock.json');
const builders = read('builders.lock.json');
const pin = lock.vm_builder.slice(lock.vm_builder.indexOf('@'));

test('registry ports are accepted only in the authority of a digest reference', () => {
  for (const name of ['registry.example:5443/tenant/guest_vm', 'localhost:5001/a', '10.0.0.1:65535/x/y', 'library/node']) {
    assert.equal(pinnedImage(name + pin), name + pin);
  }
  for (const name of [
    'https://reg/a', 'user@reg/a', 'reg:/a', 'reg:0/a', 'reg:65536/a', 'reg:abc/a',
    'reg:5:6/a', 'reg:5000/a:tag', 'reg/a:5000/b', 'reg//a', 'reg/../a', '-reg/a',
    'reg/a\nINPUT=b', 'reg/a,field=b', 'reg:5000', '/image', '',
  ]) assert.throws(() => pinnedImage(name + pin));
});

test('tags, multiple digests and truncated or uppercase pins are never immutable inputs', () => {
  for (const ref of ['repo:latest', lock.node_image + pin, lock.vm_kernel.slice(0, -1),
    'repo' + pin.toUpperCase(), 'repo' + pin + '\n', 'repo' + pin + ' ', undefined, null]) {
    assert.throws(() => pinnedImage(ref));
  }
});

test('publication and full build carry the locked guest inputs independently of web assets', () => {
  const inputs = fullInputs(lock, builders);
  assert.deepEqual(inputs, {
    go: builders.images.go, node: lock.node_image, builder: lock.vm_builder,
    daemon: lock.vm_daemon, kernel: lock.vm_kernel, snapshot: lock.debian_snapshot,
  });
  const mirror = 'registry.internal:8443/vm/daemon' + pin;
  assert.equal(fullInputs({ ...lock, vm_daemon: mirror }, builders).daemon, mirror);
});

test('missing components or a changed disk contract stop before emitting build arguments', () => {
  for (const field of ['vm_builder', 'node_image', 'vm_daemon', 'vm_kernel', 'architecture',
    'contract', 'root_disk_size', 'autoscaling_commit', 'debian_snapshot']) {
    assert.throws(() => fullInputs({ ...lock, [field]: 'invalid' }, builders));
  }
  assert.throws(() => fullInputs(lock, { images: { go: 'builder:latest' } }));
});

test('offline input uses the requested root bytes and rejects an absent or substituted root', (t) => {
  const dir = mkdtempSync(join(tmpdir(), 'functions-oci-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const root = JSON.stringify({ schemaVersion: 2, config: { digest: pin.slice(1) }, layers: [] });
  const digest = createHash('sha256').update(root).digest('hex');
  const ref = 'registry.local:5443/a@sha256:' + digest;
  mkdirSync(join(dir, 'blobs', 'sha256'), { recursive: true });
  writeFileSync(join(dir, 'oci-layout'), JSON.stringify({ imageLayoutVersion: '1.0.0' }));
  writeFileSync(join(dir, 'index.json'), JSON.stringify({
    schemaVersion: 2, manifests: [{ digest: 'sha256:' + digest, size: Buffer.byteLength(root) }],
  }));
  const blob = join(dir, 'blobs', 'sha256', digest);
  assert.throws(() => checkLayout(dir, ref));
  writeFileSync(blob, root);
  checkLayout(dir, ref);
  writeFileSync(blob, root + '\n');
  assert.throws(() => checkLayout(dir, ref), /digest mismatch/);
  assert.throws(() => checkLayout('', ref));
  assert.throws(() => checkLayout(dir + '/../other', ref));
});
