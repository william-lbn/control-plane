import assert from 'node:assert/strict';
import test from 'node:test';
import { runtimeLabels } from '../src/shared/runtimeLabels.ts';

test('show an explicit public name and the union of published PostgreSQL majors', () => {
  const labels = runtimeLabels({
    cluster_id: 'north-site',
    cluster_id_source: 'site_name',
    postgres_runtimes: [{ postgres_version: 18 }, { postgres_version: 17 }],
    compute_flavors: [{ postgres_version: 18 }, { postgres_version: 19 }],
  });
  assert.deepEqual(labels, { site: 'north-site', versions: '17 / 18 / 19' });
});

test('legacy labels and missing sources cannot invent a site identity', () => {
  for (const source of [undefined, 'legacy_region', 'unconfigured'] as const) {
    const labels = runtimeLabels({
      cluster_id: 'historical-value',
      cluster_id_source: source,
      postgres_runtimes: [{ postgres_version: 16 }],
    });
    assert.deepEqual(labels, { site: '', versions: '16' });
  }
});

test('an unavailable catalog does not imply a runtime, site, or connection status', () => {
  assert.deepEqual(runtimeLabels(null), { site: '', versions: '' });
  assert.deepEqual(
    runtimeLabels({
      cluster_id: 'bad/label',
      cluster_id_source: 'site_name',
      postgres_runtimes: [{ postgres_version: 0 }, { postgres_version: 1.5 }],
    }),
    { site: '', versions: '' },
  );
});
