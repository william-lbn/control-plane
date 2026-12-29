import test from 'node:test';
import assert from 'node:assert/strict';
import {
  birthChoices,
  cpuTracks,
  canCreateRuntime,
  sizingIssue,
  validBirthSizing,
  validSizing,
  matchingComputeChoices,
} from '../src/features/compute/sizing.ts';
import { sizingRejection } from '../src/shared/apiResponse.ts';
import type { PostgresRuntime } from '../src/api.ts';

const limits = {
  min_cpu_milli: 500,
  max_cpu_milli: 3000,
  min_memory_mib: 1024,
  max_memory_mib: 3072,
};
const offering: PostgresRuntime = {
  postgres_version: 17,
  region_id: 'example',
  flavor_id: 'standard',
  create_enabled: true,
  memory_scaling: 'vm_and_postgres',
  bounds: limits,
  memory_slot_mib: 512,
  min_selectable_max_cpu_milli: 1000,
  cpu_step_milli: 500,
};

test('An advertised CPU step controls exact edits without replacing the selected limits', () => {
  const pending = { ...limits, min_cpu_milli: 750 };
  assert.equal(validBirthSizing(pending, offering), false);
  assert.match(
    sizingIssue(pending, limits, 512, undefined, false, birthChoices(offering))!.message,
    /0\.5 vCPU/,
  );
  const peer = { ...offering, flavor_id: 'other', cpu_step_milli: 250 };
  assert.deepEqual(matchingComputeChoices([offering, peer], offering, pending), [peer]);
  assert.equal(pending.min_cpu_milli, 750);
  assert.ok(validBirthSizing({ ...limits, max_cpu_milli: 1500 }, offering));
});

test('Invalid steps, misaligned bounds and CPU floors disable a published choice', () => {
  for (const cpu_step_milli of [NaN, 0, -100, 12.5, 300, Number.MAX_SAFE_INTEGER + 1])
    assert.equal(canCreateRuntime({ ...offering, cpu_step_milli }), false);
  assert.equal(canCreateRuntime({ ...offering, min_selectable_max_cpu_milli: 1250 }), false);
  assert.ok(canCreateRuntime({ ...offering, cpu_step_milli: undefined }));
});

test('Sliders follow the selected CPU quantum and respect the other handle and capacity floor', () => {
  const birth = birthChoices(offering);
  const choice = { ...limits, min_cpu_milli: 1500, max_cpu_milli: 2000 };
  assert.deepEqual(
    cpuTracks(choice, limits, false, birth).map(({ min, max, step }) => [min, max, step]),
    [
      [500, 2000, 500],
      [1500, 3000, 500],
    ],
  );
  assert.equal(cpuTracks(limits, limits, false, birth)[1].min, 1000);
  const single = { ...choice, max_cpu_milli: 1500 };
  assert.deepEqual(
    cpuTracks(single, limits, true, birth).map(({ min, max }) => [min, max]),
    [[1000, 3000]],
  );
  assert.deepEqual(cpuTracks({ ...choice, min_cpu_milli: 750 }, limits, false, birth), []);
  assert.deepEqual(cpuTracks({ ...choice, min_cpu_milli: NaN }, limits, false, birth), []);
  assert.deepEqual(cpuTracks(choice, limits, false, { ...birth, fixedCPUOnly: true }), []);
  assert.equal(choice.max_cpu_milli, 2000);
});

test('A stored CPU interval remains locked independently of the current creation catalog', () => {
  const original = { ...limits, min_cpu_milli: 750 };
  assert.ok(validSizing(original, original, 512, undefined, true, 500));
  assert.equal(
    validSizing({ ...original, min_cpu_milli: 1000 }, original, 512, undefined, true, 500),
    false,
  );
  assert.equal(validSizing(original, original, 512, undefined, false, 500), false);
});

test('Sizing feedback shows the actual CPU quantum only for consistent hints', () => {
  const message = (step?: number) =>
    sizingRejection(422, {
      code: 'invalid_dsga_bounds',
      sizing: {
        reason: 'cpu_bounds',
        bounds: limits,
        memory_slot_mib: 512,
        min_selectable_max_cpu_milli: 1000,
        cpu_step_milli: step,
      },
    })!;
  assert.match(message(500), /CPU 步长为 0\.5 vCPU/);
  assert.doesNotMatch(message(300), /CPU 步长/);
  assert.doesNotMatch(message(), /CPU 步长/);
});
