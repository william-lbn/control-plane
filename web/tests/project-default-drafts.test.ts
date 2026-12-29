import assert from 'node:assert/strict';
import test from 'node:test';
import type { PostgresRuntime } from '../src/api';
import type { ProjectComputeDefaults } from '../src/api/projectDefaults';
import { defaultChange } from '../src/api/projectDefaults.ts';
import { birthChoices, editSizingField, sizingTransition } from '../src/features/compute/sizing.ts';
import {
  canSaveDefault,
  openDefaults,
  selectDefaultPreset,
} from '../src/features/projects/projectDefaultDrafts.ts';

const catalog = {
  postgres_version: 17,
  region_id: 'region',
  catalog_version: 'a'.repeat(64),
};
const cpu = (n: number) => ({ min_cpu_milli: n, max_cpu_milli: n });
const memory = (low: number, high = low) => ({ min_memory_mib: low, max_memory_mib: high });
const baseline = { ...cpu(1000), ...memory(1024) };
const custom = { ...cpu(1500), ...memory(1024, 4096) };
const a: PostgresRuntime = {
  ...catalog,
  flavor_id: 'a',
  create_enabled: true,
  bounds: { ...cpu(500), max_cpu_milli: 2500, ...memory(1024, 4096) },
  default_bounds: baseline,
  fixed_cpu_only: true,
  cpu_step_milli: 500,
  min_selectable_max_cpu_milli: 500,
  memory_scaling: 'vm_and_postgres',
  memory_slot_mib: 512,
  memory_birth_ranges: [memory(1024), memory(1024, 2048), memory(1024, 4096)],
};
const b = { ...a, flavor_id: 'b', default_bounds: { ...baseline, ...cpu(2000) } };
const current: ProjectComputeDefaults = {
  ...catalog,
  project_id: 'project',
  revision: 7,
  inherited: false,
  stale: false,
  flavor_id: 'a',
  autoscaling: custom,
};
const options = [a, b];
const start = () => openDefaults('actor', current, options);

test('Browsing another preset restores the saved project values instead of catalog defaults', () => {
  const other = selectDefaultPreset(start(), b);
  assert.deepEqual(other.draft?.autoscaling, b.default_bounds);
  const original = selectDefaultPreset(other, a);
  assert.deepEqual(original.draft, { flavor_id: 'a', autoscaling: custom });
  assert.equal(canSaveDefault(original), false);
  assert.deepEqual(selectDefaultPreset(other, { ...a }), other);
  const inherited = openDefaults('actor', { ...current, inherited: true }, options);
  assert.ok(canSaveDefault(inherited));
});

test('Each preset retains its own input and mode history without confirming higher limits', () => {
  const policy = {
    limits: a.bounds,
    birth: birthChoices(a),
    memoryStep: a.memory_slot_mib,
    cpuLocked: false,
  };
  const fixed = sizingTransition(custom, false, {}, policy);
  assert.ok(fixed);
  const autoscaling = { ...fixed.value, ...cpu(2000) };
  const draft = {
    flavor_id: 'a',
    autoscaling,
    editor: { drafts: fixed.drafts, fixed: true, manualMemory: true },
  };
  const other = selectDefaultPreset({ ...start(), draft }, b);
  const otherDraft = { flavor_id: 'b', autoscaling: { ...custom, ...cpu(500) } };
  const returned = selectDefaultPreset({ ...other, draft: otherDraft }, a);
  assert.ok(returned.draft?.editor);
  assert.deepEqual(returned.draft, draft);
  assert.ok(canSaveDefault(returned));
  const auto = sizingTransition(
    returned.draft.autoscaling,
    returned.draft.editor.fixed,
    returned.draft.editor.drafts,
    policy,
  );
  assert.deepEqual(auto?.value, { ...custom, ...cpu(2000) });
  assert.equal(auto?.increase, true);
  assert.deepEqual(selectDefaultPreset(returned, b).draft, otherDraft);
  assert.deepEqual(defaultChange(current, returned.draft), {
    catalog_version: current.catalog_version,
    revision: current.revision,
    flavor_id: 'a',
    autoscaling,
  });
});

test('Invalid input is retained verbatim and cannot silently become fixed or enter PATCH', () => {
  for (const autoscaling of [
    { ...custom, min_cpu_milli: NaN },
    editSizingField(custom, 'max_memory_mib', 1024, false, birthChoices(a)),
  ]) {
    const original = { ...start(), draft: { flavor_id: 'a', autoscaling } };
    assert.equal(selectDefaultPreset(original, b, true), original);
    const restored = selectDefaultPreset(selectDefaultPreset(original, b), a);
    assert.deepEqual(restored.draft?.autoscaling, autoscaling);
    assert.equal(canSaveDefault(restored), false);
  }
});

test('A retained draft is scoped to its actor, project and runtime and must pass a new catalog', () => {
  const draft = { flavor_id: 'b', autoscaling: { ...custom, ...cpu(2000) } };
  const previous = { ...selectDefaultPreset(start(), b), draft };
  assert.deepEqual(openDefaults('actor', current, options, previous), previous);
  for (const next of [
    { ...current, project_id: 'different' },
    { ...current, postgres_version: 18 },
    { ...current, region_id: 'different' },
  ]) {
    const session = openDefaults('actor', next, options, previous);
    assert.notEqual(session.draft?.flavor_id, 'b');
    assert.equal(session.other.size, 0);
  }
  assert.deepEqual(openDefaults('new', current, options, previous).draft, start().draft);
  assert.throws(() => openDefaults('actor', { ...current, revision: 6 }, options, previous));
  const changed = openDefaults('actor', { ...current, revision: 8 }, options, previous);
  assert.equal(changed.other.size, 0);
  assert.deepEqual(changed.draft, { ...draft, review: true });
  assert.equal(canSaveDefault(changed), false);
  assert.ok(canSaveDefault({ ...changed, draft: { ...draft, review: false } }));
  const catalog_version = 'b'.repeat(64);
  const narrowed = { ...b, catalog_version, memory_birth_ranges: [memory(1024)] };
  const updated = openDefaults(
    'actor',
    { ...current, catalog_version },
    [{ ...a, catalog_version }, narrowed],
    previous,
  );
  assert.deepEqual(updated.draft?.autoscaling, draft.autoscaling);
  assert.equal(canSaveDefault({ ...updated, draft: { ...draft, review: false } }), false);
  assert.equal(canSaveDefault({ ...previous, options: [a] }), false);
});

test('A stale stored default requires an explicit choice, and a confirmed reset drops old drafts', () => {
  const session = openDefaults('actor', { ...current, stale: true }, options);
  assert.equal(session.draft, undefined);
  assert.equal(canSaveDefault(session), false);
  const chosen = selectDefaultPreset(session, a);
  assert.deepEqual(chosen.draft?.autoscaling, custom);
  assert.equal(canSaveDefault(chosen), true);
  const carried = selectDefaultPreset(chosen, b, true);
  assert.deepEqual(carried.draft?.autoscaling, custom);
  const reset = openDefaults(
    'actor',
    {
      ...current,
      inherited: true,
      revision: current.revision + 1,
      autoscaling: baseline,
    },
    options,
  );
  assert.equal(reset.other.size, 0);
  assert.deepEqual(reset.draft?.autoscaling, baseline);
  assert.deepEqual(selectDefaultPreset(reset, b).draft?.autoscaling, b.default_bounds);
});
