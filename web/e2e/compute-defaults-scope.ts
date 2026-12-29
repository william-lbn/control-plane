import assert from 'node:assert/strict';
import { constants } from 'node:fs';
import { open, lstat, realpath } from 'node:fs/promises';
import path from 'node:path';
import type { BrowserContext, TestInfo } from '@playwright/test';
import { branchScope, hash, type OrderFixture } from './retained-order';
import type {
  IdlePolicy,
  LifecycleCapability,
  MemoryBirthRange,
  PostgresRuntime,
} from '../src/api';
import type { DefaultSelection, ProjectComputeDefaults } from '../src/api/projectDefaults';

export type Fixture = Pick<
  OrderFixture,
  'origin' | 'org_id' | 'project_id' | 'branch_id' | 'timeline_id' | 'writer_id'
> & {
  site: '228';
  cluster_id: string;
  isolated_acceptance: true;
  admin_id: string;
  editor_id: string;
  admin_state: string;
  editor_state: string;
} & (
    | { target: DefaultSelection; override: DefaultSelection; idle_target?: never }
    | { idle_target: IdlePolicy; target?: never; override?: never }
  );
export type Snapshot = Required<ProjectComputeDefaults>;
export type Catalog = Map<
  string,
  {
    min: number;
    max: number;
    floor: number;
    cpu_step_milli: number;
    memoryOnly?: MemoryBirthRange[];
    lifecycle_capability: LifecycleCapability;
  }
>;
export type Change =
  | { group: 'idle'; value: IdlePolicy | null }
  | { group: 'sizing'; value: DefaultSelection | null };
type Client = BrowserContext;
const token = /^[a-f0-9]{64}$/;
const id = /^[A-Za-z0-9_-]{1,120}$/;
const positive = (value: number) => Number.isSafeInteger(value) && value > 0;
const fields = ['min_cpu_milli', 'max_cpu_milli', 'min_memory_mib', 'max_memory_mib'] as const;

export async function readPrivate(file: string) {
  assert(path.isAbsolute(file));
  const f = await open(file, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
  try {
    const s = await f.stat();
    assert(s.isFile() && (s.mode & 0o077) === 0 && s.size > 0 && s.size < 1024 * 1024);
    return JSON.parse(await f.readFile('utf8'));
  } finally {
    await f.close();
  }
}

function validChoice(item: DefaultSelection) {
  const b = item.autoscaling;
  assert(typeof item.flavor_id === 'string' && /^[a-zA-Z0-9_.-]{1,128}$/.test(item.flavor_id));
  assert(Object.keys(b).length === 4 && fields.every((k) => positive(b[k])));
  assert(b.min_cpu_milli <= b.max_cpu_milli && b.min_memory_mib <= b.max_memory_mib);
}
function validIdle(value: IdlePolicy, cap?: LifecycleCapability) {
  assert(Object.keys(value).length === 2 && typeof value.scale_to_zero === 'boolean');
  const seconds = value.idle_timeout_seconds;
  assert(positive(seconds));
  if (cap) {
    const min = cap.min_idle_timeout_seconds;
    assert(
      seconds >= min &&
        seconds <= cap.max_idle_timeout_seconds &&
        (seconds - min) % cap.step_seconds === 0,
    );
    assert(!value.scale_to_zero || cap.enabled);
  }
}
function checkedCapability(value?: LifecycleCapability) {
  assert(
    value &&
      // Before an endpoint exists, no workload can prove a resume path.
      (!('resume_mode' in value) || value.resume_mode === 'unverified') &&
      Object.keys(value).length === ('resume_mode' in value ? 9 : 8) &&
      typeof value.enabled === 'boolean' &&
      value.can_disable === true &&
      typeof value.reason === 'string' &&
      [
        'available',
        'creation_disabled',
        'dsga_resume_disabled',
        'dsga_auto_suspend_disabled',
        'dsga_supply_required',
        'runtime_unavailable',
      ].includes(value.reason) &&
      value.enabled === (value.reason === 'available') &&
      positive(value.min_idle_timeout_seconds) &&
      positive(value.max_idle_timeout_seconds) &&
      positive(value.step_seconds) &&
      typeof value.default_scale_to_zero === 'boolean',
  );
  validIdle(
    {
      scale_to_zero: value.default_scale_to_zero,
      idle_timeout_seconds: value.default_idle_timeout_seconds,
    },
    value,
  );
  return value;
}

function selectedRuntime(options: PostgresRuntime[], d: Snapshot, item: DefaultSelection) {
  const candidates = options.filter(
    (x) =>
      x.flavor_id === item.flavor_id &&
      x.postgres_version === d.postgres_version &&
      x.region_id === d.region_id &&
      x.catalog_version === d.catalog_version,
  );
  assert(candidates.length === 1);
  const r = candidates[0];
  const q = r.cpu_step_milli;
  const b = item.autoscaling;
  const lim = r.bounds;
  assert(
    r.create_enabled === true &&
      (r.memory_scaling === 'fixed' || r.memory_scaling === 'vm_and_postgres'),
  );
  assert(typeof q === 'number' && positive(q) && positive(r.memory_slot_mib));
  const floor = r.min_selectable_max_cpu_milli ?? lim.max_cpu_milli;
  const memoryOnly = r.fixed_cpu_only === true && r.memory_scaling === 'vm_and_postgres';
  assert(
    fields.every((k) => positive(lim[k])) &&
      positive(floor) &&
      lim.min_cpu_milli % q === 0 &&
      lim.max_cpu_milli % q === 0 &&
      floor % q === 0 &&
      lim.min_cpu_milli <= floor &&
      floor <= lim.max_cpu_milli &&
      b.min_cpu_milli >= lim.min_cpu_milli &&
      b.max_cpu_milli <= lim.max_cpu_milli &&
      b.max_cpu_milli >= floor &&
      b.min_cpu_milli % q === 0 &&
      b.max_cpu_milli % q === 0 &&
      (!r.fixed_cpu_only || b.min_cpu_milli === b.max_cpu_milli),
  );
  if (memoryOnly) {
    const defaults = r.default_bounds;
    const pairs = r.memory_birth_ranges;
    assert(
      defaults && r.min_selectable_max_cpu_milli === floor && Array.isArray(pairs) && pairs.length,
    );
    validChoice({ flavor_id: item.flavor_id, autoscaling: defaults });
    assert(
      defaults.min_cpu_milli === defaults.max_cpu_milli &&
        defaults.min_cpu_milli >= floor &&
        defaults.max_cpu_milli <= lim.max_cpu_milli &&
        defaults.min_cpu_milli % q === 0,
    );
    assert(
      pairs.every(
        ({ min_memory_mib: lo, max_memory_mib: hi }) =>
          positive(lo) &&
          positive(hi) &&
          lo <= hi &&
          lo >= lim.min_memory_mib &&
          hi <= lim.max_memory_mib &&
          lo % r.memory_slot_mib === 0 &&
          hi % r.memory_slot_mib === 0,
      ),
    );
    assert(
      pairs.some(
        (pair) =>
          pair.min_memory_mib === defaults.min_memory_mib &&
          pair.max_memory_mib === defaults.max_memory_mib,
      ),
    );
  }
  assert(
    b.min_memory_mib >= lim.min_memory_mib &&
      b.max_memory_mib <= lim.max_memory_mib &&
      b.min_memory_mib % r.memory_slot_mib === 0 &&
      b.max_memory_mib % r.memory_slot_mib === 0 &&
      (r.memory_scaling !== 'fixed' || b.min_memory_mib === b.max_memory_mib) &&
      (r.memory_birth_ranges ?? [lim]).some(
        (pair) =>
          pair.min_memory_mib === b.min_memory_mib && pair.max_memory_mib === b.max_memory_mib,
      ),
  );
  const cap = checkedCapability(r.lifecycle_capability);
  validIdle(d.lifecycle, cap);
  return {
    min: lim.min_cpu_milli,
    max: lim.max_cpu_milli,
    floor,
    cpu_step_milli: q,
    ...(memoryOnly ? { memoryOnly: r.memory_birth_ranges } : {}),
    lifecycle_capability: cap,
  };
}

// Validate all inputs before opening any authenticated page. Never load arbitrary
// localStorage, application credentials or cookies for another site.
export async function loadFixture(file: string, baseURL: string | undefined) {
  const f: Fixture = await readPrivate(file);
  const scope = branchScope(f);
  assert(f.origin === baseURL && f.site === '228' && f.isolated_acceptance === true);
  assert(
    typeof f.admin_id === 'string' &&
      id.test(f.admin_id) &&
      typeof f.editor_id === 'string' &&
      id.test(f.editor_id),
  );
  assert(typeof f.cluster_id === 'string' && id.test(f.cluster_id));
  assert(f.admin_id !== f.editor_id && f.admin_state !== f.editor_state);
  if (f.idle_target !== undefined) {
    assert(f.target === undefined && f.override === undefined);
    validIdle(f.idle_target);
  } else {
    for (const choice of [f.target, f.override]) {
      assert(Object.keys(choice).length === 2);
      validChoice(choice);
    }
    assert(!sameChoice(f.override, f.target));
  }
  return { f, scope };
}
export async function consoleState(f: Fixture, actor: 'admin' | 'editor') {
  const state = await readPrivate(actor === 'admin' ? f.admin_state : f.editor_state);
  assert(Array.isArray(state.cookies));
  const host = new URL(f.origin).hostname;
  const cookies = ['neon_v2_session', 'neon_v2_csrf'].map((name) => {
    const selected = state.cookies.filter(
      (c: { name: string; domain: string }) => c.name === name && c.domain === host,
    );
    assert(
      selected.length === 1 &&
        selected[0].path === '/' &&
        typeof selected[0].value === 'string' &&
        selected[0].value.length > 0,
    );
    return selected[0];
  });
  return { cookies, origins: [] };
}
export async function read(c: Client, url: string) {
  const response = await c.request.get(url, {
    maxRedirects: 0,
    maxRetries: 0,
    timeout: 20000,
    headers: { 'Cache-Control': 'no-cache' },
  });
  assert(response.status() === 200);
  return response.json();
}
export const projectPath = (f: Fixture) => '/api/v1/projects/' + f.project_id;
export async function snapshot(c: Client, f: Fixture): Promise<Snapshot> {
  const d: Snapshot = await read(c, projectPath(f) + '/compute-defaults');
  assert(
    d.project_id === f.project_id &&
      positive(d.postgres_version) &&
      typeof d.region_id === 'string' &&
      id.test(d.region_id) &&
      Number.isSafeInteger(d.revision) &&
      d.revision >= 0 &&
      typeof d.catalog_version === 'string' &&
      token.test(d.catalog_version) &&
      typeof d.inherited === 'boolean' &&
      typeof d.stale === 'boolean',
  );
  validChoice(d);
  const cap = checkedCapability(d.lifecycle_capability);
  validIdle(d.lifecycle, cap);
  assert(typeof d.lifecycle_inherited === 'boolean');
  if (d.lifecycle_inherited)
    assert(
      d.lifecycle.scale_to_zero === cap.default_scale_to_zero &&
        d.lifecycle.idle_timeout_seconds === cap.default_idle_timeout_seconds,
    );
  // Persist only documented settings fields. Even a reconciliation receipt
  // must never copy an arbitrary API object or an error response.
  return {
    project_id: d.project_id,
    postgres_version: d.postgres_version,
    region_id: d.region_id,
    revision: d.revision,
    catalog_version: d.catalog_version,
    inherited: d.inherited,
    stale: d.stale,
    flavor_id: d.flavor_id,
    autoscaling: d.autoscaling,
    lifecycle: d.lifecycle,
    lifecycle_inherited: d.lifecycle_inherited,
    lifecycle_capability: cap,
  };
}
export async function identify(
  c: Client,
  f: Fixture,
  permission: 'admin' | 'editor',
  original?: Snapshot,
) {
  const project = projectPath(f);
  const session = await read(c, '/api/v1/session');
  const p = await read(c, project);
  const branch = await read(c, project + '/branches/' + f.branch_id);
  assert(session.user.id === (permission === 'admin' ? f.admin_id : f.editor_id));
  assert(
    p.id === f.project_id &&
      p.org_id === f.org_id &&
      p.source === 'managed' &&
      p.state === 'ready' &&
      p.branch_compute_mode === 'separate' &&
      p.effective_permission === permission,
  );
  assert(positive(p.postgres_version) && p.region_id);
  const caps = await read(c, '/api/v1/capabilities');
  // Reject a stale lab label even if an old fixture still contains it.
  // This check supplements the approved origin, session and resource IDs.
  assert(
    caps.cluster_id_source === 'site_name' &&
      caps.cluster_id === f.cluster_id &&
      caps.features.endpoint_create.enabled === true,
  );
  assert(
    branch.id === f.branch_id &&
      branch.project_id === p.id &&
      branch.timeline_id === f.timeline_id &&
      branch.state === 'ready' &&
      !branch.expires_at,
  );
  const d = await snapshot(c, f);
  assert(
    d.project_id === p.id &&
      d.postgres_version === p.postgres_version &&
      d.region_id === p.region_id,
  );
  assert(!d.stale);
  const catalog: Catalog = new Map();
  const items: DefaultSelection[] = f.idle_target !== undefined ? [d] : [d, f.target, f.override];
  if (original) items.push(original);
  for (const item of items)
    catalog.set(item.flavor_id, selectedRuntime(caps.compute_flavors, d, item));
  assert.deepStrictEqual(catalog.get(d.flavor_id)?.lifecycle_capability, d.lifecycle_capability);
  if (f.idle_target) validIdle(f.idle_target, d.lifecycle_capability);
  return { defaults: d, catalog };
}

// Compare every retained branch and every existing endpoint including its
// observed state and workload identity. Exclude time-varying resource counters.
export async function inventory(c: Client, f: Fixture) {
  const project = projectPath(f);
  const branches = await read(c, project + '/branches');
  // The branches handler currently caps the query even with a null cursor.
  assert(
    Array.isArray(branches.items) &&
      branches.items.length > 0 &&
      branches.items.length < 100 &&
      branches.next_cursor === null,
  );
  const timelines = new Map<string, string>();
  for (const branch of branches.items) {
    assert(
      branch.project_id === f.project_id &&
        branch.state === 'ready' &&
        typeof branch.id === 'string' &&
        /^br_[a-f0-9]{16}$/.test(branch.id) &&
        typeof branch.timeline_id === 'string' &&
        /^[a-f0-9]{32}$/.test(branch.timeline_id) &&
        !timelines.has(branch.id),
    );
    timelines.set(branch.id, branch.timeline_id);
  }
  assert(timelines.get(f.branch_id) === f.timeline_id);
  const root = project + '/endpoints';
  const page = await read(c, root);
  assert(Array.isArray(page.items) && page.items.length > 0 && page.next_cursor === null);
  function policy(e: Record<string, unknown>) {
    assert(typeof e.id === 'string' && /^ep_[a-f0-9]{16}$/.test(e.id));
    assert(
      e.project_id === f.project_id &&
        typeof e.branch_id === 'string' &&
        timelines.has(e.branch_id),
    );
    assert(e.endpoint_type === 'read_write' || e.endpoint_type === 'read_only');
    assert(
      typeof e.scale_to_zero === 'boolean' &&
        typeof e.idle_timeout_seconds === 'number' &&
        positive(e.idle_timeout_seconds) &&
        typeof e.version === 'number' &&
        Number.isSafeInteger(e.version) &&
        fields.every((k) => e[k] === null || Number.isSafeInteger(e[k])),
    );
    const runtime = e.runtime as Record<string, unknown>;
    assert(
      (e.state === 'active' || e.state === 'suspended') &&
        e.observed_state === e.state &&
        runtime.observed_state === e.state,
    );
    if (e.state === 'active')
      assert(typeof runtime.workload_uid === 'string' && runtime.workload_uid.length > 0);
    if (e.id === f.writer_id)
      assert(
        e.branch_id === f.branch_id &&
          e.endpoint_type === 'read_write' &&
          fields.every((k) => {
            const v = e[k];
            return typeof v === 'number' && positive(v);
          }),
      );
    return {
      id: e.id,
      branch: e.branch_id,
      kind: e.endpoint_type,
      version: e.version,
      state: e.state,
      workload: e.workload_kind,
      uid: runtime.workload_uid ?? null,
      scale: e.scale_to_zero,
      seconds: e.idle_timeout_seconds,
      flavor: e.flavor_id ?? null,
      bounds: fields.map((k) => e[k]),
    };
  }
  const rows = page.items.map(policy) as ReturnType<typeof policy>[];
  const ids = new Set(rows.map((r) => r.id));
  assert(ids.has(f.writer_id) && ids.size === rows.length);
  rows.sort((a, b) => a.id.localeCompare(b.id));
  for (const row of rows) assert.deepStrictEqual(policy(await read(c, root + '/' + row.id)), row);
  return {
    count: rows.length,
    branches: timelines.size,
    replicas: rows.filter((row) => row.kind === 'read_only').length,
    sha256: hash(JSON.stringify([[...timelines].sort(), rows])),
  };
}
function sameChoice(a: DefaultSelection, b: DefaultSelection) {
  return a.flavor_id === b.flavor_id && fields.every((k) => a.autoscaling[k] === b.autoscaling[k]);
}
export function guard(
  f: Fixture,
  d: Snapshot,
  catalog: Catalog,
  endpoints: { count: number; sha256: string },
) {
  const idle = (p: IdlePolicy) => [p.scale_to_zero, p.idle_timeout_seconds];
  const choice = (c: DefaultSelection) => [c.flavor_id, ...fields.map((k) => c.autoscaling[k])];
  return hash(
    JSON.stringify([
      'B7-228-change-restore-v2',
      f.idle_target ? 'idle-change-restore' : 'change-restore',
      f.origin,
      f.cluster_id,
      branchScope(f),
      f.admin_id,
      f.editor_id,
      d.postgres_version,
      d.region_id,
      d.catalog_version,
      d.revision,
      d.inherited,
      choice(d),
      d.lifecycle_inherited,
      idle(d.lifecycle),
      [...catalog].sort(([a], [b]) => a.localeCompare(b)),
      f.idle_target !== undefined ? idle(f.idle_target) : [choice(f.target), choice(f.override)],
      endpoints.sha256,
    ]),
  );
}
export async function reserveOnce(info: TestInfo, binding: string) {
  assert(
    info.retry === 0 &&
      info.repeatEachIndex === 0 &&
      info.project.repeatEach === 1 &&
      info.project.retries === 0 &&
      info.config.workers === 1,
  );
  assert(process.env.NEON_B7_DEFAULTS_APPROVAL_SHA256 === binding && token.test(binding));
  const dir = process.env.NEON_E2E_PRIVATE_DIR;
  assert(dir && path.isAbsolute(dir));
  const s = await lstat(dir);
  assert(s.isDirectory() && (s.mode & 0o077) === 0);
  const output = await realpath(info.project.outputDir);
  const claims = await realpath(dir);
  assert(claims !== output && !claims.startsWith(output + path.sep));
  // The private directory must survive separate Playwright attempts. An
  // interrupted run with the same approved binding is always read-only.
  const lock = await open(path.join(dir, 'b7-defaults-' + binding + '.claim'), 'wx', 0o600);
  try {
    await lock.writeFile(binding + '\n');
    await lock.sync();
  } finally {
    await lock.close();
  }
}
