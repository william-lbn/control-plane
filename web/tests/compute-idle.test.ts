import assert from 'node:assert/strict';
import test from 'node:test';
import type { LifecycleCapability, PostgresRuntime } from '../src/api';
import type { ProjectComputeDefaults } from '../src/api/projectDefaults';
import {
  defaultChange,
  matchesSavedDefault,
  matchesSavedIdle,
  projectIdleChange,
} from '../src/api/projectDefaults.ts';
import {
  canEditIdle,
  confirmedIdle,
  idleDefault,
  idleIssue,
  idleRequest,
} from '../src/features/compute/idlePolicy.ts';
import { endpointComputeFields } from '../src/features/projects/endpointDefaults.ts';

const cap: LifecycleCapability = {
  enabled: true,
  reason: 'available',
  can_disable: true,
  min_idle_timeout_seconds: 43,
  max_idle_timeout_seconds: 179,
  step_seconds: 17,
  default_idle_timeout_seconds: 94,
  default_scale_to_zero: false,
};
const off = { scale_to_zero: false, idle_timeout_seconds: cap.default_idle_timeout_seconds };
const on = {
  scale_to_zero: true,
  idle_timeout_seconds: cap.min_idle_timeout_seconds + cap.step_seconds,
};
const unavailable = { ...cap, enabled: false, reason: 'dsga_resume_disabled' };
const project = {
  id: 'project',
  state: 'ready',
  source: 'managed',
  effective_permission: 'editor' as const,
  branch_compute_mode: 'separate' as const,
  postgres_version: 17,
  region_id: 'region',
};
const bounds = {
  min_cpu_milli: 750,
  max_cpu_milli: 1750,
  min_memory_mib: 1536,
  max_memory_mib: 2560,
};
const runtime: PostgresRuntime = {
  postgres_version: project.postgres_version,
  region_id: project.region_id,
  flavor_id: 'elastic',
  catalog_version: 'a'.repeat(64),
  bounds,
  memory_scaling: 'vm_and_postgres',
  memory_slot_mib: 512,
  create_enabled: true,
  lifecycle_capability: cap,
};
const defaults: ProjectComputeDefaults = {
  project_id: project.id,
  postgres_version: project.postgres_version,
  region_id: project.region_id,
  flavor_id: runtime.flavor_id!,
  catalog_version: runtime.catalog_version!,
  autoscaling: bounds,
  inherited: true,
  stale: false,
  revision: 0,
  lifecycle: off,
  lifecycle_capability: cap,
  lifecycle_inherited: true,
};

test('The published range and step control the exact idle timeout', () => {
  assert.deepEqual(idleDefault(cap), off);
  for (const seconds of [
    cap.min_idle_timeout_seconds,
    on.idle_timeout_seconds,
    cap.max_idle_timeout_seconds,
  ]) {
    assert.equal(idleIssue({ ...on, idle_timeout_seconds: seconds }, cap), '');
  }
  for (const seconds of [
    NaN,
    0,
    cap.min_idle_timeout_seconds - 1,
    cap.max_idle_timeout_seconds + 1,
    on.idle_timeout_seconds + 1,
    on.idle_timeout_seconds + 0.5,
  ]) {
    assert.ok(idleIssue({ ...off, idle_timeout_seconds: seconds }, cap));
  }
  for (const invalid of [
    undefined,
    { ...cap, step_seconds: 0 },
    { ...cap, default_idle_timeout_seconds: 0 },
  ]) {
    assert.equal(canEditIdle(invalid), false);
    assert.equal(idleDefault(invalid), undefined);
  }
});

test('An unavailable controller cannot enable suspension but can permit disabling it', () => {
  assert.ok(idleIssue(on, unavailable));
  assert.equal(idleIssue(off, unavailable), '');
  assert.ok(idleIssue(on, { ...cap, reason: 'unknown' }));
  const pending = { ...unavailable, can_disable: false, reason: 'suspension_pending' };
  assert.equal(canEditIdle(pending), false);
  assert.ok(idleIssue(off, pending));
  assert.equal(projectIdleChange({ ...defaults, lifecycle_capability: undefined }, off), undefined);
});

test('Idle changes and resets leave even a stale project resource choice untouched', () => {
  const current = {
    ...defaults,
    stale: true,
    inherited: false,
    lifecycle: on,
    lifecycle_inherited: false,
    lifecycle_capability: unavailable,
  };
  const guard = { revision: current.revision, catalog_version: current.catalog_version };
  assert.equal(projectIdleChange(current, on), undefined);
  assert.deepEqual(projectIdleChange(current, off), { ...guard, lifecycle: off });
  assert.deepEqual(projectIdleChange(current, null), { ...guard, lifecycle_inherited: true });
  assert.deepEqual(defaultChange(current, null), { ...guard, inherited: true });
  const saved = {
    ...current,
    revision: current.revision + 1,
    lifecycle: off,
    lifecycle_inherited: true,
  };
  assert.ok(matchesSavedIdle(current, null, saved));
  assert.equal(matchesSavedIdle(current, off, saved), false);
  for (const diff of [
    { revision: 0 },
    { project_id: 'other' },
    { catalog_version: 'changed' },
    { flavor_id: 'other' },
    { stale: false },
    { lifecycle: on },
  ]) {
    assert.equal(matchesSavedIdle(current, null, { ...saved, ...diff }), false);
  }
  assert.equal(
    matchesSavedDefault(defaults, null, { ...defaults, revision: 1, lifecycle: on }),
    false,
  );
});

test('Each creation mode protects the inherited groups and only sends explicit overrides', () => {
  const create = (custom: boolean, idle: boolean) =>
    endpointComputeFields(project, defaults, runtime, custom ? bounds : null, idle ? on : null);
  const inherit = {
    catalog_version: defaults.catalog_version,
    compute_defaults_revision: defaults.revision,
  };
  const choose = {
    catalog_version: defaults.catalog_version,
    flavor_id: defaults.flavor_id,
    autoscaling: bounds,
  };
  assert.deepEqual(create(false, false), inherit);
  assert.deepEqual(create(false, true), { ...inherit, lifecycle: on });
  assert.deepEqual(create(true, false), { ...choose, lifecycle_revision: defaults.revision });
  assert.deepEqual(create(true, true), { ...choose, lifecycle: on });
  assert.equal(
    endpointComputeFields(
      project,
      defaults,
      { ...runtime, lifecycle_capability: undefined },
      null,
      on,
    ),
    undefined,
  );
  assert.equal(
    endpointComputeFields(
      project,
      defaults,
      { ...runtime, lifecycle_capability: unavailable },
      null,
      on,
    ),
    undefined,
  );
});

test('A new flavor uses its own capability even when the previous flavor has expired', () => {
  const blocked = { ...defaults, lifecycle: on, lifecycle_capability: unavailable };
  const original = { ...runtime, lifecycle_capability: unavailable };
  assert.equal(endpointComputeFields(project, blocked, original, null), undefined);
  assert.ok(endpointComputeFields(project, blocked, original, null, off));
  assert.ok(
    endpointComputeFields(
      project,
      { ...blocked, stale: true },
      { ...runtime, flavor_id: 'alternative' },
      bounds,
    ),
  );
  assert.equal(endpointComputeFields(project, defaults, original, bounds, on), undefined);
});

test('Idle readback must match the endpoint, version, timeout and flag', () => {
  const target = { project_id: project.id, id: 'endpoint', version: 23 };
  const actual = { ...target, ...on, version: target.version + 1 };
  assert.deepEqual(idleRequest(actual), on);
  assert.ok(confirmedIdle(target, on, actual));
  for (const diff of [
    { id: 'other' },
    { project_id: 'other' },
    { version: target.version },
    { version: actual.version + 1 },
    { scale_to_zero: false },
    { idle_timeout_seconds: off.idle_timeout_seconds },
  ]) {
    assert.equal(confirmedIdle(target, on, { ...actual, ...diff }), false);
  }
});
