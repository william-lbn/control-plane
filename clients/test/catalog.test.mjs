import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { describe, operationDetail, search, operations } from '../catalog.mjs';

// Read both public contracts independently. Counting entries misses a dropped
// operation replaced by a different route, and breaks legitimate API additions.
async function publishedOperations() {
  const spec = JSON.parse(await readFile(new URL('../../contracts/openapi-v1.json', import.meta.url), 'utf8'));
  const docs = await readFile(new URL('../../docs/API.md', import.meta.url), 'utf8');
  const expected = new Map();
  for (const [path, item] of Object.entries(spec.paths)) {
    for (const [verb, operation] of Object.entries(item)) {
      if (!/^(get|head|post|put|patch|delete|options|trace)$/.test(verb)) continue;
      const { operationId: id } = operation;
      assert.equal(typeof id, 'string', verb + ' ' + path);
      assert.ok(id.trim() && !expected.has(id), 'Missing or duplicate operation ID on ' + verb + ' ' + path);
      expected.set(id, { id, method: verb.toUpperCase(), path });
    }
  }
  // API.md also contains worked examples. Use the generated operation
  // index only, bounded by the same headings as generate-api-docs.mjs.
  const text = docs.replaceAll('\r\n', '\n');
  const start = text.indexOf('## 2. 操作索引\n');
  const end = text.indexOf('\n## 3.', start);
  assert.ok(start >= 0 && end > start, 'Missing published operation index');
  const rows = [...text.slice(start, end).matchAll(/^\| ([A-Z]+) \| \x60([^\x60\r\n]+)\x60 \| \x60([^\x60\r\n]+)\x60 \|/gm)]
    .map(([, method, path, id]) => ({ id, method, path }));
  const order = (a, b) => a.id < b.id ? -1 : a.id > b.id ? 1 : 0;
  const published = [...expected.values()].sort(order);
  assert.ok(published.length > 0, 'Empty OpenAPI contract');
  assert.deepEqual(rows.sort(order), published, 'Public operation index differs from OpenAPI');
  return published;
}

test('Catalog covers the exact API once and cursors bind filter and source', async () => {
  const expected = await publishedOperations();
  assert.deepEqual(operations.map(({ id, method, path }) => ({ id, method, path })), expected);
  for (const [id, method] of [['getProjectComputeDefaults', 'GET'], ['updateProjectComputeDefaults', 'PATCH']]) {
    const entry = describe(id);
    assert.equal(entry.path, '/api/v1/projects/{project}/compute-defaults');
    assert.equal(entry.method, method);
    assert.equal(entry.read_only, method === 'GET');
  }
  for (const id of ['startManualResumePrewarm', 'cancelManualResumePrewarm']) {
    assert.equal(describe(id).method, 'POST');
    assert.equal(describe(id).read_only, false);
  }
  assert.equal(describe('getEndpointSizing').path, '/api/v1/projects/{project}/endpoints/{endpoint}/sizing');
  assert.equal(describe('getEndpointSizing').read_only, true);
  assert.equal(describe('getEndpointMemoryAutoscaling').path,
    '/api/v1/projects/{project}/endpoints/{endpoint}/autoscaling');
  assert.equal(describe('getEndpointMemoryAutoscaling').read_only, true);
  const ids = [], seen = new Set(), cursors = new Set(); let cursor;
  do {
    const result = search({ limit: 17, cursor });
    assert.equal(result.total, expected.length);
    assert.ok(result.items.length > 0);
    for (const item of result.items) {
      assert.ok(!seen.has(item.operation_id));
      seen.add(item.operation_id);
      ids.push(item.operation_id);
      assert.deepEqual({ id: item.operation_id, method: item.method, path: item.path }, expected[ids.length - 1]);
    }
    assert.ok(!cursors.has(result.next_cursor), 'Repeated catalog cursor');
    cursors.add(result.next_cursor);
    cursor = result.next_cursor;
  } while (cursor);
  assert.deepEqual(ids, expected.map(op => op.id));
  const first = search({ limit: 1 });
  assert.throws(() => search({ query: 'different', cursor: first.next_cursor }), /mismatched/);
  const stale = JSON.parse(Buffer.from(first.next_cursor, 'base64url').toString('utf8'));
  stale.catalog = '';
  assert.throws(() => search({ cursor: Buffer.from(JSON.stringify(stale)).toString('base64url') }), /mismatched/);
  assert.equal(describe('getProject').path, '/api/v1/projects/{project}');
  assert.equal(describe('createProject').read_only, false);
  assert(Object.keys(operationDetail('createProject').referenced_schemas).length > 0);
});
