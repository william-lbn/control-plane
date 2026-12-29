import assert from 'node:assert/strict';
import { constants } from 'node:fs';
import { open, lstat, realpath } from 'node:fs/promises';
import path from 'node:path';
import type { BrowserContext, TestInfo } from '@playwright/test';
import { branchScope, hash, type OrderFixture } from './retained-order';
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
  target: DefaultSelection;
  override: DefaultSelection;
};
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
  assert(b.min_cpu_milli % 250 === 0 && b.max_cpu_milli % 250 === 0);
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
  for (const choice of [f.target, f.override]) {
    assert(Object.keys(choice).length === 2);
    validChoice(choice);
  }
  assert(!sameChoice(f.override, f.target));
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
export async function snapshot(c: Client, f: Fixture): Promise<ProjectComputeDefaults> {
  const d: ProjectComputeDefaults = await read(c, projectPath(f) + '/compute-defaults');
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
  };
}
export async function identify(c: Client, f: Fixture, permission: 'admin' | 'editor') {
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
  assert(positive(p.postgres_version) && p.postgres_version > 16 && p.region_id);
  const caps = await read(c, '/api/v1/capabilities');
  assert(caps.cluster_id === f.cluster_id && caps.features.endpoint_create.enabled === true);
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
  for (const item of [d, f.target, f.override]) {
    const candidates = caps.compute_flavors.filter(
      (x: Record<string, unknown>) =>
        x.flavor_id === item.flavor_id &&
        x.postgres_version === d.postgres_version &&
        x.region_id === d.region_id &&
        x.catalog_version === d.catalog_version,
    );
    assert(candidates.length === 1 && candidates[0].create_enabled === true);
  }
  return d;
}

// Compare the complete nondeleted set, not a selected grid row or a runtime
// sample. Live CPU and memory counters may move; policy values may not.
export async function inventory(c: Client, f: Fixture) {
  const root = projectPath(f) + '/endpoints';
  const page = await read(c, root);
  assert(Array.isArray(page.items) && page.items.length > 0 && page.next_cursor === null);
  const rows = page.items.map((e: Record<string, unknown>) => {
    assert(typeof e.id === 'string' && /^ep_[a-f0-9]{16}$/.test(e.id));
    assert(
      e.project_id === f.project_id &&
        typeof e.branch_id === 'string' &&
        /^br_[a-f0-9]{16}$/.test(e.branch_id),
    );
    assert(e.endpoint_type === 'read_write' || e.endpoint_type === 'read_only');
    assert(
      typeof e.scale_to_zero === 'boolean' &&
        Number.isSafeInteger(e.idle_timeout_seconds) &&
        Number.isSafeInteger(e.version),
    );
    for (const field of fields) assert(e[field] === null || Number.isSafeInteger(e[field]));
    return [
      e.id,
      e.branch_id,
      e.endpoint_type,
      e.version,
      e.scale_to_zero,
      e.idle_timeout_seconds,
      e.flavor_id ?? null,
      ...fields.map((k) => e[k]),
    ];
  }) as unknown[][];
  const ids = rows.map((r) => r[0]);
  assert(new Set(ids).size === ids.length);
  const writer = rows.find((r) => r[0] === f.writer_id);
  assert(
    writer &&
      writer[1] === f.branch_id &&
      writer[2] === 'read_write' &&
      writer.slice(-4).every((v) => typeof v === 'number' && positive(v)),
  );
  const detail = await read(c, root + '/' + f.writer_id);
  assert(
    detail.project_id === f.project_id &&
      detail.id === f.writer_id &&
      detail.branch_id === f.branch_id &&
      detail.endpoint_type === 'read_write',
  );
  assert(
    fields.every((k, i) => detail[k] === writer[writer.length - 4 + i]) &&
      detail.version === writer[3],
  );
  rows.sort((a, b) => String(a[0]).localeCompare(String(b[0])));
  return { count: rows.length, sha256: hash(JSON.stringify(rows)) };
}
export function sameChoice(a: DefaultSelection, b: DefaultSelection) {
  return a.flavor_id === b.flavor_id && fields.every((k) => a.autoscaling[k] === b.autoscaling[k]);
}
export function guard(
  f: Fixture,
  d: ProjectComputeDefaults,
  endpoints: { count: number; sha256: string },
) {
  const choice = (c: DefaultSelection) => [c.flavor_id, ...fields.map((k) => c.autoscaling[k])];
  return hash(
    JSON.stringify([
      'B7-228-change-restore-v1',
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
      choice(f.target),
      choice(f.override),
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
