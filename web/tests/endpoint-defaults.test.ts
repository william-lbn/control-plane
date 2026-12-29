import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api';
import type { ProjectComputeDefaults } from '../src/api/projectDefaults';
import type { EndpointProject } from '../src/features/projects/endpointDefaults';
import {
  canCreateEndpoint,
  endpointComputeFields,
  usesProjectDefaults,
  validLegacyBounds,
} from '../src/features/projects/endpointDefaults.ts';

const project: EndpointProject = {
  id: 'p',
  source: 'managed',
  state: 'ready',
  effective_permission: 'editor',
  branch_compute_mode: 'separate',
  postgres_version: 17,
  region_id: 'r',
};
const automatic = {
  min_cpu_milli: 750,
  max_cpu_milli: 2750,
  min_memory_mib: 1536,
  max_memory_mib: 4608,
};
const fixed = {
  min_cpu_milli: 1750,
  max_cpu_milli: 1750,
  min_memory_mib: 2560,
  max_memory_mib: 2560,
};
const preview: ProjectComputeDefaults = {
  project_id: project.id,
  region_id: project.region_id,
  postgres_version: project.postgres_version,
  revision: 0,
  catalog_version: 'c',
  inherited: true,
  stale: false,
  flavor_id: 'a',
  autoscaling: automatic,
};
const runtime: PostgresRuntime = {
  flavor_id: preview.flavor_id,
  catalog_version: preview.catalog_version,
  postgres_version: project.postgres_version,
  region_id: project.region_id,
  memory_scaling: 'vm_and_postgres',
  memory_slot_mib: 512,
  min_selectable_max_cpu_milli: automatic.min_cpu_milli,
  memory_birth_ranges: [automatic, fixed],
  bounds: automatic,
  create_enabled: true,
};

test('using or restoring project defaults sends only both preview guards, including revision zero', () => {
  for (const value of [
    preview,
    { ...preview, revision: 9, inherited: false, autoscaling: fixed },
  ]) {
    const draft = { ...fixed };
    assert.deepEqual(endpointComputeFields(project, value, runtime, null), {
      compute_defaults_revision: value.revision,
      catalog_version: value.catalog_version,
    });
    const override = endpointComputeFields(project, value, runtime, draft);
    assert.deepEqual(override, {
      flavor_id: runtime.flavor_id,
      autoscaling: fixed,
      catalog_version: value.catalog_version,
    });
    assert.deepEqual(endpointComputeFields(project, value, runtime, null), {
      compute_defaults_revision: value.revision,
      catalog_version: value.catalog_version,
    });
    assert.deepEqual(draft, fixed);
  }
});

test('explicit fixed and automatic overrides preserve units and omit unrelated request fields', () => {
  const other = { ...runtime, flavor_id: 'b' };
  for (const requested of [fixed, automatic]) {
    const draft = { ...requested, revision: 21, catalog_version: 'ignored', flavor_id: 'ignored' };
    const fields = endpointComputeFields(project, preview, other, draft);
    assert.deepEqual(fields, {
      flavor_id: other.flavor_id,
      autoscaling: requested,
      catalog_version: preview.catalog_version,
    });
    assert.notEqual(fields?.autoscaling, draft);
  }
});

test('stale defaults require a deliberate valid override and invalid drafts never inherit', () => {
  const stale = { ...preview, stale: true };
  assert.equal(endpointComputeFields(project, stale, runtime, null), undefined);
  assert.deepEqual(endpointComputeFields(project, stale, runtime, fixed), {
    flavor_id: runtime.flavor_id,
    autoscaling: fixed,
    catalog_version: preview.catalog_version,
  });
  for (const draft of [
    { ...automatic, min_cpu_milli: NaN },
    { ...automatic, max_cpu_milli: automatic.max_cpu_milli + 250 },
    { ...automatic, max_memory_mib: fixed.max_memory_mib },
  ]) {
    assert.equal(endpointComputeFields(project, preview, runtime, draft), undefined);
    assert.equal(
      endpointComputeFields(project, { ...preview, autoscaling: draft }, runtime, null),
      undefined,
    );
  }
  assert.equal(
    endpointComputeFields(project, preview, { ...runtime, flavor_id: 'b' }, null),
    undefined,
  );
});

test('missing, mismatched or withdrawn inputs block both creation modes', () => {
  for (const draft of [null, automatic]) {
    for (const value of [
      undefined,
      { ...preview, revision: -1 },
      { ...preview, revision: 0.5 },
      { ...preview, project_id: 'another' },
      { ...preview, region_id: 'another' },
      { ...preview, postgres_version: 18 },
      { ...preview, catalog_version: '' },
    ])
      assert.equal(endpointComputeFields(project, value, runtime, draft), undefined);
    for (const row of [
      undefined,
      { ...runtime, create_enabled: false },
      { ...runtime, catalog_version: 'changed' },
      { ...runtime, region_id: 'another' },
      { ...runtime, postgres_version: 18 },
      { ...runtime, flavor_id: undefined },
    ])
      assert.equal(endpointComputeFields(project, preview, row, draft), undefined);
  }
});

test('view access cannot authorize a write and legacy projects do not load managed defaults', () => {
  const viewer = { ...project, effective_permission: 'viewer' as const };
  assert.equal(usesProjectDefaults(viewer), true);
  assert.equal(endpointComputeFields(viewer, preview, runtime, null), undefined);
  assert.equal(endpointComputeFields(viewer, preview, runtime, automatic), undefined);
  assert.equal(canCreateEndpoint(project, 'another'), false);
  for (const postgres_version of [16, project.postgres_version]) {
    const legacy = {
      ...project,
      postgres_version,
      branch_compute_mode: 'inline_optional' as const,
    };
    assert.equal(canCreateEndpoint(legacy, legacy.id), true);
    assert.equal(usesProjectDefaults(legacy), false);
  }
  for (const branch_compute_mode of ['unavailable', undefined] as const) {
    const blocked = { ...project, branch_compute_mode };
    assert.equal(canCreateEndpoint(blocked, blocked.id), false);
    assert.equal(usesProjectDefaults(blocked), false);
  }
  assert.equal(usesProjectDefaults({ ...project, source: 'external' }), false);
  assert.equal(usesProjectDefaults({ ...project, state: 'deleting' }), false);
  assert.equal(usesProjectDefaults(undefined), false);
});

test('legacy inputs require complete ordered values and respect published limits when available', () => {
  assert.equal(validLegacyBounds(fixed), true);
  assert.equal(validLegacyBounds({ ...fixed, max_memory_mib: NaN }), false);
  assert.equal(validLegacyBounds({ ...fixed, min_cpu_milli: fixed.max_cpu_milli + 1 }), false);
  assert.equal(
    validLegacyBounds(
      { ...automatic, max_memory_mib: automatic.max_memory_mib + runtime.memory_slot_mib },
      runtime,
    ),
    false,
  );
});
