import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import test from 'node:test';
import { confirmLocks, sourceLocks } from '../../../tools/functions-build-receipt.mjs';

const paths = [
  '.dockerignore', '.github/workflows/functions-vm.yml', 'containers/builders.lock.json',
  'containers/functions.lock.json', 'Dockerfile.functions-rootfs', 'Dockerfile.functions-vm',
  'tools/build-functions-vm.sh', 'tools/functions-build-inputs.mjs', 'tools/functions-build-receipt.mjs',
  'api/go.mod', 'api/go.sum', 'api/cmd/function-supervisor/main.go', 'api/internal/functions/bundle.go',
  'services/functions/package.json', 'services/functions/package-lock.json',
  'services/functions/guest/image-spec.yaml', 'services/functions/guest/inittab',
  'services/functions/runtime/server.mjs',
];
const content = (path) => Buffer.from(path + '\n');
const digest = (alg, input) => createHash(alg).update(input).digest('hex');

function entry(path) {
  const data = content(path);
  const blob = digest('sha1', Buffer.concat([Buffer.from('blob ' + data.length + '\0'), data]));
  return '100644 blob ' + blob + '\t' + path + '\0';
}
const records = paths.map(entry).join('');

test('full receipt includes Go and guest source changes in canonical file order', () => {
  const next = [...paths, 'api/internal/functions/new.go', 'services/functions/runtime/event.mjs'];
  const expected = next.slice().sort().map((path) => digest('sha256', content(path)) + '  ' + path + '\n').join('');
  assert.equal(sourceLocks(next.reverse().map(entry).join(''), content), expected);
  confirmLocks(Buffer.from(expected), expected);
});

test('source verification rejects stale files under the same name', () => {
  for (const stale of ['api/go.sum', 'tools/build-functions-vm.sh', 'services/functions/runtime/server.mjs']) {
    assert.throws(() => sourceLocks(records, (path) => content(path === stale ? 'changed' : path)), /differs/);
  }
});

test('missing modules, locks or runtime directories cannot produce a full receipt', () => {
  for (const path of paths) {
    assert.throws(() => sourceLocks(records.replace(entry(path), ''), content), /Missing/);
  }
});

test('ambiguous paths and incomplete Git records are refused', () => {
  for (const tree of [records.slice(0, -1), records + entry(paths[0]),
    records + entry('services/functions/runtime/../outside.mjs'), records + entry('unexpected'),
    records.replace('100644', '120000')]) {
    assert.throws(() => sourceLocks(tree, content));
  }
});

test('a valid subset of checksums cannot stand in for the reviewed receipt', () => {
  const expected = sourceLocks(records, content);
  const lines = expected.trimEnd().split('\n');
  for (const partial of [expected.slice(0, -1), lines.slice(1).join('\n') + '\n', expected + expected, '']) {
    assert.throws(() => confirmLocks(Buffer.from(partial), expected), /complete reviewed tree/);
  }
});
