import assert from 'node:assert/strict';
import test from 'node:test';
import type { LifecycleCapability, PostgresRuntime } from '../src/api';
import type { ProjectComputeDefaults } from '../src/api/projectDefaults';
import {
  defaultChange,
  matchesSavedDefault,
  projectDefaultOptions,
  resolveProjectDefault,
} from '../src/api/projectDefaults.ts';
import type { EndpointProject } from '../src/features/projects/endpointDefaults';
import { endpointComputeFields } from '../src/features/projects/endpointDefaults.ts';

const project: EndpointProject = {
  id: 'project',
  source: 'managed',
  state: 'ready',
  effective_permission: 'editor',
  branch_compute_mode: 'separate',
  postgres_version: 17,
  region_id: 'region',
};
const scope = {
  postgres_version: project.postgres_version,
  region_id: project.region_id,
  catalog_version: 'a'.repeat(64),
};
const capability: LifecycleCapability = {
  enabled: true,
  can_disable: true,
  reason: 'available',
  min_idle_timeout_seconds: 90,
  max_idle_timeout_seconds: 900,
  step_seconds: 30,
  default_idle_timeout_seconds: 180,
  default_scale_to_zero: false,
};
const bounds = {
  min_cpu_milli: 500,
  max_cpu_milli: 2500,
  min_memory_mib: 1024,
  max_memory_mib: 4096,
};
const custom = { ...bounds, min_cpu_milli: 1250 };
const policy = { scale_to_zero: true, idle_timeout_seconds: 240 };
const defaults: ProjectComputeDefaults = {
  ...scope,
  project_id: project.id,
  flavor_id: '',
  autoscaling: bounds,
  revision: 0,
  inherited: true,
  stale: false,
  lifecycle: {
    scale_to_zero: false,
    idle_timeout_seconds: capability.default_idle_timeout_seconds,
  },
  lifecycle_inherited: true,
  lifecycle_capability: capability,
};
const release: PostgresRuntime = {
  ...scope,
  bounds,
  create_enabled: true,
  memory_scaling: 'vm_and_postgres',
  cpu_step_milli: 250,
  memory_slot_mib: 512,
  lifecycle_capability: capability,
};
const legacy = { compute_flavors: [], postgres_runtimes: [release] };

test('An unnamed release preserves its empty ID on project PATCH and exact readback', () => {
  const choices = projectDefaultOptions(defaults, {
    compute_flavors: [],
    postgres_runtimes: [
      { ...release, region_id: 'another' },
      release,
      { ...release, postgres_version: project.postgres_version + 1 },
    ],
  });
  assert.equal(choices.length, 1);
  assert.equal(resolveProjectDefault(defaults, choices), choices[0]);
  assert.equal(choices[0].flavor_id, '');
  assert.equal('flavor_id' in release, false);
  const selection = { flavor_id: '', autoscaling: custom };
  const guard = { revision: defaults.revision, catalog_version: scope.catalog_version };
  assert.deepEqual(defaultChange(defaults, selection), { ...guard, ...selection });
  const saved = { ...defaults, ...selection, revision: 1, inherited: false };
  assert.ok(matchesSavedDefault(defaults, selection, saved));
  assert.equal(resolveProjectDefault(saved, choices), choices[0]);
  assert.deepEqual(defaultChange(saved, null), { ...guard, revision: 1, inherited: true });
  assert.equal(matchesSavedDefault(defaults, selection, { ...saved, flavor_id: 'new' }), false);
});

test('Unnamed overrides send only autoscaling and protect each inherited group', () => {
  const [row] = projectDefaultOptions(defaults, legacy);
  const inherit = { catalog_version: scope.catalog_version, compute_defaults_revision: 0 };
  const choose = { catalog_version: scope.catalog_version, autoscaling: custom };
  assert.deepEqual(endpointComputeFields(project, defaults, row, null), inherit);
  assert.deepEqual(endpointComputeFields(project, defaults, row, null, policy), {
    ...inherit,
    lifecycle: policy,
  });
  assert.deepEqual(endpointComputeFields(project, defaults, row, custom), {
    ...choose,
    lifecycle_revision: 0,
  });
  assert.deepEqual(endpointComputeFields(project, defaults, row, custom, policy), {
    ...choose,
    lifecycle: policy,
  });
  const stale = { ...defaults, inherited: false, stale: true, revision: 7 };
  assert.equal(resolveProjectDefault(stale, [row]), undefined);
  assert.equal(endpointComputeFields(project, stale, row, null), undefined);
  assert.deepEqual(endpointComputeFields(project, stale, row, custom), {
    ...choose,
    lifecycle_revision: stale.revision,
  });
});

test('A v3 default projection cannot stand in for a missing or disabled named flavor', () => {
  const named = { ...release, flavor_id: 'standard', default_flavor: true };
  const current = { ...defaults, flavor_id: named.flavor_id };
  const caps = { ...legacy, compute_flavors: [named] };
  assert.deepEqual(projectDefaultOptions(current, caps), [named]);
  assert.deepEqual(projectDefaultOptions(current, legacy), []);
  assert.deepEqual(projectDefaultOptions(defaults, { postgres_runtimes: [release] }), []);
  for (const row of [
    named,
    { ...named, create_enabled: false },
    { ...named, region_id: 'other' },
    { ...named, catalog_version: 'b'.repeat(64) },
    { ...release, flavor_id: '' },
  ]) {
    assert.deepEqual(projectDefaultOptions(defaults, { ...legacy, compute_flavors: [row] }), []);
  }
  const stale = { ...defaults, stale: true, inherited: false };
  const choices = projectDefaultOptions(stale, caps);
  assert.deepEqual(choices, [named]);
  assert.equal(resolveProjectDefault(stale, choices), undefined);
  assert.deepEqual(endpointComputeFields(project, stale, named, custom), {
    autoscaling: custom,
    flavor_id: named.flavor_id,
    catalog_version: scope.catalog_version,
    lifecycle_revision: stale.revision,
  });
});

test('A same-scope duplicate, invalid token or unavailable birth capability blocks selection', () => {
  for (const postgres_runtimes of [
    [],
    [release, release],
    [release, { ...release, create_enabled: false }],
    [release, { ...release, catalog_version: 'b'.repeat(64) }],
    [{ ...release, region_id: 'other' }],
    [{ ...release, postgres_version: project.postgres_version + 1 }],
    [{ ...release, catalog_version: 'b'.repeat(64) }],
    [{ ...release, flavor_id: '' }],
    [{ ...release, default_flavor: true }],
    [{ ...release, create_enabled: false }],
    [{ ...release, memory_scaling: 'vm' as const }],
    [{ ...release, memory_birth_ranges: [] }],
    [{ ...release, cpu_step_milli: 0 }],
    [{ ...release, lifecycle_capability: undefined }],
    [
      {
        ...release,
        lifecycle_capability: { ...capability, enabled: false, reason: 'runtime_unavailable' },
      },
    ],
  ]) {
    assert.deepEqual(projectDefaultOptions(defaults, { ...legacy, postgres_runtimes }), []);
  }
  const catalog_version = 'invalid';
  assert.deepEqual(
    projectDefaultOptions(
      { ...defaults, catalog_version },
      {
        ...legacy,
        postgres_runtimes: [{ ...release, catalog_version }],
      },
    ),
    [],
  );
});

test('Unnamed endpoint creation rechecks identity, authority, sizing and idle readiness', () => {
  const [row] = projectDefaultOptions(defaults, legacy);
  const cap = { ...capability, enabled: false, reason: 'dsga_resume_disabled' };
  const off = { ...defaults, lifecycle_capability: cap };
  const [disabled] = projectDefaultOptions(off, {
    ...legacy,
    postgres_runtimes: [{ ...release, lifecycle_capability: cap }],
  });
  for (const draft of [null, custom]) {
    for (const target of [
      { ...project, id: 'other' },
      { ...project, effective_permission: 'viewer' as const },
      { ...project, branch_compute_mode: 'inline_optional' as const },
      { ...project, state: 'deleting' },
    ]) {
      assert.equal(endpointComputeFields(target, defaults, row, draft), undefined);
    }
    for (const invalid of [
      release,
      { ...release, flavor_id: '' },
      { ...row, create_enabled: false },
    ])
      assert.equal(endpointComputeFields(project, defaults, invalid, draft), undefined);
    assert.equal(endpointComputeFields(project, off, row, draft), undefined);
    assert.ok(endpointComputeFields(project, off, disabled, draft));
    assert.equal(endpointComputeFields(project, off, disabled, draft, policy), undefined);
  }
  assert.equal(
    endpointComputeFields(project, defaults, row, { ...custom, min_cpu_milli: 1251 }),
    undefined,
  );
});
