import assert from 'node:assert/strict';
import test from 'node:test';
import {
  defaultChange,
  matchesSavedDefault,
  resolveProjectDefault,
  selectableDefaults,
} from '../src/api/projectDefaults.ts';
import type { ProjectComputeDefaults } from '../src/api/projectDefaults.ts';
import type { PostgresRuntime } from '../src/api.ts';

const bounds = {
  min_cpu_milli: 500,
  max_cpu_milli: 2000,
  min_memory_mib: 1024,
  max_memory_mib: 4096,
};
const scope = {
  postgres_version: 17,
  region_id: 'example',
  flavor_id: 'elastic',
  catalog_version: 'a'.repeat(64),
};
const current: ProjectComputeDefaults = {
  ...scope,
  project_id: 'project',
  revision: 12,
  autoscaling: bounds,
  inherited: true,
  stale: false,
};
const runtime: PostgresRuntime = {
  ...scope,
  bounds,
  create_enabled: true,
  memory_scaling: 'vm_and_postgres',
  memory_slot_mib: 512,
};

test('Project defaults require one currently creatable flavor in the same version, region and catalog', () => {
  assert.equal(resolveProjectDefault(current, [runtime]), runtime);
  for (const diff of [
    { catalog_version: 'b'.repeat(64) },
    { region_id: 'elsewhere' },
    { postgres_version: 18 },
    { create_enabled: false },
    { catalog_version: undefined },
  ]) {
    assert.equal(resolveProjectDefault(current, [{ ...runtime, ...diff }]), undefined);
  }
  assert.equal(resolveProjectDefault(current, [runtime, runtime]), undefined);
  assert.equal(
    resolveProjectDefault({ ...current, autoscaling: { ...bounds, max_memory_mib: 2048 } }, [
      runtime,
    ]),
    undefined,
  );
});

test('A stale project choice must be explicitly replaced, never silently resized', () => {
  const stale = { ...current, stale: true, inherited: false };
  assert.equal(resolveProjectDefault(stale, [runtime]), undefined);
  assert.deepEqual(selectableDefaults(stale, [runtime]), [runtime]);
  const changed = { ...bounds, min_cpu_milli: 1000, host: 'hidden' };
  assert.deepEqual(defaultChange(stale, { flavor_id: 'elastic', autoscaling: changed }), {
    revision: 12,
    catalog_version: scope.catalog_version,
    flavor_id: 'elastic',
    autoscaling: { ...bounds, min_cpu_milli: 1000 },
  });
});

test('Reset carries only version guards and inheritance intent', () => {
  const custom = { ...current, inherited: false };
  assert.deepEqual(defaultChange(custom, null), {
    revision: 12,
    catalog_version: scope.catalog_version,
    inherited: true,
  });
  assert.ok(matchesSavedDefault(custom, null, { ...current, revision: 13 }));
  assert.equal(matchesSavedDefault(custom, null, { ...custom, revision: 13 }), false);
});

test('Explicit saving and inheritance stay distinct even with identical quantities', () => {
  const saved = { ...current, revision: 13, inherited: false };
  assert.ok(matchesSavedDefault(current, current, saved));
  for (const diff of [
    { inherited: true },
    { revision: 14 },
    { revision: 12 },
    { stale: true },
    { project_id: 'other' },
    { catalog_version: 'b'.repeat(64) },
    { flavor_id: 'other' },
    { autoscaling: { ...bounds, max_cpu_milli: 1750 } },
  ]) {
    assert.equal(matchesSavedDefault(current, current, { ...saved, ...diff }), false);
  }
});
