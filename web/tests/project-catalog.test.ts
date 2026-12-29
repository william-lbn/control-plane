import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api.ts';
import {
  creationReview,
  projectCatalogFields,
  projectCatalogRefresh,
  replayScope,
} from '../src/features/projects/projectCatalog.ts';

const legacy: PostgresRuntime = {
  postgres_version: 17,
  region_id: 'region',
  flavor_id: 'standard',
  create_enabled: true,
  memory_scaling: 'vm_and_postgres',
  memory_slot_mib: 1024,
  bounds: {
    min_cpu_milli: 500,
    max_cpu_milli: 1000,
    min_memory_mib: 1024,
    max_memory_mib: 2048,
  },
};
const first = 'a'.repeat(64);
const second = 'b'.repeat(64);
const choice: PostgresRuntime = { ...legacy, catalog_version: first, project_catalog_guard: true };
const updated = { ...choice, catalog_version: second };
const vm: PostgresRuntime = {
  ...legacy,
  postgres_version: 16,
  memory_scaling: 'vm',
  flavor_id: undefined,
};

test('a managed project requires both an explicit guard and a regional token', () => {
  assert.equal(projectCatalogFields(legacy), undefined);
  assert.equal(projectCatalogFields({ ...legacy, catalog_version: first }), undefined);
  assert.equal(projectCatalogFields({ ...legacy, memory_scaling: 'fixed' }), undefined);
  assert.equal(projectCatalogFields(choice, [choice, updated]), undefined);
  assert.deepEqual(projectCatalogFields(choice), { catalog_version: first });
  assert.deepEqual(projectCatalogFields({ ...choice, flavor_id: undefined }), {
    catalog_version: first,
  });
  assert.equal(projectCatalogFields({ ...choice, postgres_version: 16 }), undefined);
  for (const catalog_version of [undefined, '', 'a', first.toUpperCase()])
    assert.equal(projectCatalogFields({ ...choice, catalog_version }), undefined);
});

test('only the original PostgreSQL 16 VM can omit the project guard', () => {
  assert.deepEqual(projectCatalogFields(vm), {});
  assert.equal(projectCatalogFields({ ...vm, postgres_version: 17 }), undefined);
  assert.equal(projectCatalogFields({ ...vm, memory_scaling: 'fixed' }), undefined);
  assert.equal(projectCatalogFields({ ...vm, project_catalog_guard: true }), undefined);
  assert.equal(projectCatalogRefresh(vm, [legacy, vm], false), 'ready');
});

test('refresh cannot downgrade or reuse a rejected project catalog', () => {
  assert.equal(projectCatalogRefresh(choice, [choice], true), 'retry');
  assert.equal(projectCatalogRefresh(choice, [legacy], true), 'retry');
  assert.equal(projectCatalogRefresh(choice, [legacy], false), 'retry');
  assert.equal(projectCatalogRefresh(choice, [updated, choice], true), 'retry');
  assert.equal(projectCatalogRefresh(choice, [updated, legacy], true), 'retry');
  assert.equal(projectCatalogRefresh(choice, [{ ...updated, catalog_version: '' }], true), 'retry');
});

test('changed project policies require confirmation even at unchanged bounds', () => {
  assert.equal(projectCatalogRefresh(choice, [updated], true), 'confirm');
  assert.equal(projectCatalogRefresh(choice, [updated], false), 'confirm');
  assert.equal(
    projectCatalogRefresh(choice, [{ ...updated, flavor_id: 'different' }], true),
    'confirm',
  );
  assert.equal(
    projectCatalogRefresh(choice, [{ ...updated, region_id: 'other' }, choice], false),
    'ready',
  );
  assert.equal(projectCatalogRefresh(legacy, [legacy], false), 'retry');
  assert.equal(projectCatalogRefresh(legacy, [updated], false), 'confirm');
});

test('unrelated regions, majors and legacy VM rows do not block a guarded refresh', () => {
  const unrelated = [vm, { ...legacy, region_id: 'other' }, { ...legacy, postgres_version: 18 }];
  const choices = [...unrelated, updated];
  assert.deepEqual(projectCatalogFields(updated, choices), { catalog_version: second });
  assert.equal(projectCatalogRefresh(choice, choices, true), 'confirm');
  assert.equal(projectCatalogRefresh(choice, [...unrelated, choice], false), 'ready');
  assert.equal(projectCatalogRefresh(choice, [...unrelated, choice], true), 'retry');
  assert.equal(projectCatalogRefresh(choice, unrelated, true), 'confirm');
});

test('the submission token follows the exact project or endpoint payload', () => {
  const project = projectCatalogFields(choice);
  const reader = { catalog_version: second, compute_defaults_revision: 1 };
  const writer = { catalog_version: second, autoscaling: legacy.bounds, lifecycle_revision: 2 };
  assert.equal(creationReview('project', project, reader), project);
  assert.equal(creationReview('endpoint', project, reader), reader);
  assert.equal(creationReview('endpoint', project, writer), writer);
  assert.equal(creationReview('endpoint', project, undefined), undefined);
  assert.equal(creationReview('branch', project, reader), undefined);
  assert.equal(
    creationReview('project', projectCatalogFields(vm), reader)?.catalog_version,
    undefined,
  );
});

test('receipt reconciliation binds route and public revisions without copying the password', () => {
  const request = { catalog_version: first, compute_defaults_revision: 1, password: 'sensitive' };
  const scope = replayScope('original', request);
  assert.equal(scope.includes(request.password), false);
  assert.equal(replayScope('original', { ...request }), scope);
  assert.notEqual(replayScope('other', request), scope);
  assert.notEqual(replayScope('original', { ...request, catalog_version: second }), scope);
  assert.notEqual(replayScope('original', { ...request, compute_defaults_revision: 2 }), scope);
  assert.notEqual(replayScope('original', { ...request, lifecycle_revision: 1 }), scope);
});
