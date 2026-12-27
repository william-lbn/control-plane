import assert from 'node:assert/strict';
import test from 'node:test';
import { sizingRejection } from '../src/shared/apiResponse.ts';

const limits = {
  min_cpu_milli: 750,
  max_cpu_milli: 3500,
  min_memory_mib: 1536,
  max_memory_mib: 6144,
};
const offer = {
  bounds: limits,
  min_selectable_max_cpu_milli: 1250,
  memory_slot_mib: 512,
};
const code = 'invalid_dsga_bounds';

test('a CPU rejection shows the published floor separately from the envelope', () => {
  const sizing = { ...offer, reason: 'cpu_bounds' };
  const message = sizingRejection(422, { code, sizing });
  assert.ok(message);
  assert.match(message, /CPU 范围/);
  assert.match(message, /0\.75–3\.5 vCPU \/ 1\.5–6 GiB/);
  assert.match(message, /上限至少为 1\.25 vCPU/);
  assert.match(message, /重新获取可用规格/);
});

test('memory rejection distinguishes slot errors from unavailable pairs', () => {
  const sizing = { ...offer, reason: 'memory_bounds' };
  const message = sizingRejection(422, { code, sizing });
  assert.ok(message);
  assert.match(message, /内存范围或步长/);
  assert.match(message, /步长为 512 MiB/);
  const pairs = [
    { min_memory_mib: 1536, max_memory_mib: 1536 },
    { min_memory_mib: 3072, max_memory_mib: 6144 },
  ];
  const pair = { ...offer, reason: 'memory_pair', memory_birth_ranges: pairs };
  const hint = sizingRejection(422, { code, sizing: pair });
  assert.ok(hint);
  assert.match(hint, /不支持所选的内存上下限组合/);
  assert.match(hint, /1\.5、3–6 GiB/);
  const empty = sizingRejection(422, { code, sizing: { ...pair, memory_birth_ranges: [] } });
  assert.ok(empty);
  assert.match(empty, /没有可选内存组合/);
});

test('older and malformed rejections never echo free text or invalid ranges', () => {
  const original = { code, message: 'private', password: 'private' };
  const fallback = sizingRejection(422, original);
  assert.ok(fallback);
  assert.doesNotMatch(fallback, /private|GiB|vCPU/);
  for (const bad of [
    { memory_slot_mib: 0 },
    { min_selectable_max_cpu_milli: 4000 },
    { bounds: { ...limits, min_cpu_milli: 'private' } },
    { bounds: { ...limits, max_memory_mib: 512 } },
  ]) {
    const sizing = { ...offer, reason: 'private', ...bad };
    assert.equal(sizingRejection(422, { ...original, sizing }), fallback);
  }
  const sizing = { ...offer, reason: 'private', memory_birth_ranges: [{ min_memory_mib: 1 }] };
  const safe = sizingRejection(422, { ...original, sizing });
  assert.ok(safe);
  assert.doesNotMatch(safe, /private|组合/);
});

test('unrelated responses keep their original error path', () => {
  assert.equal(sizingRejection(409, { code, sizing: offer }), undefined);
  assert.equal(sizingRejection(422, { code: 'other', sizing: offer }), undefined);
  assert.equal(sizingRejection(422, null), undefined);
});
