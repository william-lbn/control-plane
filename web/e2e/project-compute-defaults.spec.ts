import { expect, test, type BrowserContext, type Locator, type Page } from '@playwright/test';
import assert from 'node:assert/strict';
import { mkdir, rename, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { isDeepStrictEqual } from 'node:util';
import { hash } from './retained-order';
import {
  consoleState,
  guard,
  identify,
  inventory,
  loadFixture,
  projectPath,
  snapshot,
  reserveOnce,
  type Change,
  type Snapshot,
} from './compute-defaults-scope';
import {
  checkSettings,
  creationPreview,
  draftChange,
  idlePanel,
  readDuring,
  settings,
} from './compute-defaults-form';

function body(d: Snapshot, selection: Change) {
  const guard = { revision: d.revision, catalog_version: d.catalog_version };
  if (selection.group === 'idle')
    return selection.value
      ? { ...guard, lifecycle: selection.value }
      : { ...guard, lifecycle_inherited: true };
  return { ...guard, ...(selection.value ?? { inherited: true }) };
}

type Attempt = {
  action: string;
  payload: ReturnType<typeof body>;
  status?: number;
  request_id_sha256?: string;
};
function recordResponse(attempt: Attempt, status: number, headers: Record<string, string>) {
  attempt.status = status;
  const requestId = headers['x-request-id'];
  if (requestId) attempt.request_id_sha256 = hash(requestId);
}

// Select this spec alone in a fresh live evidence directory. The protected
// NEON_B7_DEFAULTS_FIXTURE names an absolute mode 0600 JSON file shaped as
// Fixture in compute-defaults-scope.ts. Set NEON_E2E_BASE_URL to the exact
// authorized 228 Console HTTPS origin. Use a dedicated, quiescent project,
// an existing writer and two independent protected Console storage states.
// No passwords, SQL, endpoint creation or cleanup. Use valid, distinct target
// and override sizes from the live catalog, with target unlike the original.
// For the independent idle check supply only idle_target (scale_to_zero,
// idle_timeout_seconds) in place of both sizing choices. It must be distinct
// from the saved policy. Use idle-change-restore only for that separate scope.
// The default observe pass emits a proposed binding, never permission to act.
// Only a separate approval for the exact settings exercise may supply both
// NEON_B7_DEFAULTS_MODE (change-restore or idle-change-restore, matching
// the selected group) and NEON_B7_DEFAULTS_APPROVAL_SHA256.
// Keep NEON_E2E_PRIVATE_DIR (0700) outside the per-run evidence directory.
// Approval covers one admin change, two denied probes and one guarded restore.
// Preserve the claim across attempts. On unknown outcome keep the project
// isolated, reconcile by GET and audit history, then seek separate authority
// for any repair. No PATCH is retried, even on a lost reply.
test('B7 project compute defaults on a retained isolated 228 project', async ({
  browser,
  baseURL,
}, info) => {
  const fixture = process.env.NEON_B7_DEFAULTS_FIXTURE;
  test.skip(!fixture, 'Dedicated isolated project and authenticated Console states required');
  const mode = process.env.NEON_B7_DEFAULTS_MODE ?? 'observe';
  const clients: BrowserContext[] = [];
  const checks: string[] = [];
  const attempts: Attempt[] = [];
  const observations: {
    stage: string;
    at: string;
    revision: number;
    admin_sha256: string;
    editor_sha256: string;
    endpoints_sha256: string;
  }[] = [];
  const evidence: Record<string, unknown> = {
    checks,
    attempts,
    observations,
    result: 'incomplete',
    endpoint_creation: 'not_exercised',
    sql: 'not_exercised',
    suspend_or_resume: 'not_exercised',
    runtime_acceptance: false,
    started_at: new Date().toISOString(),
  };
  const receipt = info.outputPath('b7-project-compute-defaults.json');
  let stage = 'protected fixture';
  async function save(check?: string) {
    if (check) checks.push(check);
    evidence.stage = stage;
    await mkdir(path.dirname(receipt), { recursive: true });
    await writeFile(receipt + '.pending', JSON.stringify(evidence, null, 2) + '\n', {
      mode: 0o600,
    });
    await rename(receipt + '.pending', receipt);
  }
  try {
    assert(mode === 'observe' || mode === 'change-restore' || mode === 'idle-change-restore');
    evidence.mode = mode;
    assert(
      info.project.use.trace === 'off' &&
        info.project.use.video === 'off' &&
        info.project.use.screenshot === 'off',
    );
    const { f, scope } = await loadFixture(fixture!, baseURL);
    const authorizedMode = f.idle_target ? 'idle-change-restore' : 'change-restore';
    assert(mode === 'observe' || mode === authorizedMode);
    const endpoint = projectPath(f) + '/compute-defaults';
    const url = f.origin + endpoint;
    let unexpected = false;
    let expected: { page: Page; payload: ReturnType<typeof body> } | undefined;
    let observed = 0;
    async function client(actor: 'admin' | 'editor') {
      const context = await browser.newContext({
        baseURL: f.origin,
        storageState: await consoleState(f, actor),
        locale: 'zh-CN',
        serviceWorkers: 'block',
        viewport: { width: 1536, height: 1024 },
      });
      clients.push(context);
      // Fail closed before a browser request can create an order. Forward
      // real traffic untouched. No substituted responses or request edits.
      await context.route('**/*', async (route) => {
        const r = route.request();
        const onSite = new URL(r.url()).origin === f.origin;
        if (onSite && ['GET', 'HEAD', 'OPTIONS'].includes(r.method())) return route.continue();
        let allowed = false;
        try {
          allowed =
            !unexpected &&
            actor === 'admin' &&
            !!expected &&
            observed === 0 &&
            r.method() === 'PATCH' &&
            r.url() === url &&
            !r.serviceWorker() &&
            r.frame().page() === expected.page &&
            isDeepStrictEqual(r.postDataJSON(), expected.payload);
        } catch {
          allowed = false;
        }
        if (allowed) {
          observed++;
          return route.continue();
        }
        unexpected = true;
        return route.abort('blockedbyclient');
      });
      return context;
    }
    stage = 'verified site, permissions and existing endpoint set';
    const admin = await client('admin');
    const editor = await client('editor');
    const { defaults: original, catalog } = await identify(admin, f, 'admin');
    const before = await inventory(admin, f);
    const binding = guard(f, original, catalog, before);
    const wasInherited = f.idle_target ? original.lifecycle_inherited : original.inherited;
    const previous: Change =
      f.idle_target !== undefined
        ? { group: 'idle', value: original.lifecycle }
        : {
            group: 'sizing',
            value: { flavor_id: original.flavor_id, autoscaling: original.autoscaling },
          };
    const reset: Change = f.idle_target
      ? { group: 'idle', value: null }
      : { group: 'sizing', value: null };
    const priorSelection = wasInherited ? reset : previous;
    const staleDraft = wasInherited ? previous : reset;
    const change: Change =
      f.idle_target !== undefined
        ? { group: 'idle', value: f.idle_target }
        : { group: 'sizing', value: f.target };
    const firstPreview = f.idle_target !== undefined ? f.idle_target : f.target;
    assert(!isDeepStrictEqual(previous.value, change.value));
    const targetOption = catalog.get(
      f.idle_target !== undefined ? original.flavor_id : f.target.flavor_id,
    );
    assert(targetOption);
    const proposed: Snapshot = {
      ...original,
      ...(f.idle_target !== undefined
        ? { lifecycle: f.idle_target, lifecycle_inherited: false }
        : {
            ...f.target,
            inherited: false,
            lifecycle_capability: targetOption.lifecycle_capability,
          }),
      revision: original.revision + 1,
    };
    const restored = { ...original, revision: original.revision + 2 };
    Object.assign(evidence, {
      scope,
      origin_sha256: hash(f.origin),
      cluster_id_sha256: hash(f.cluster_id),
      original,
      existing_endpoints: before,
      catalog: [...catalog],
      requested_mode: authorizedMode,
      target: change.value,
      override: f.override,
    });
    async function verify(want: Snapshot) {
      assert(!unexpected);
      const expectedRead = { defaults: want, catalog };
      const adminRead = await identify(admin, f, 'admin', original);
      const editorRead = await identify(editor, f, 'editor', original);
      const retained = await inventory(admin, f);
      observations.push({
        stage,
        at: new Date().toISOString(),
        revision: adminRead.defaults.revision,
        admin_sha256: hash(JSON.stringify(adminRead.defaults)),
        editor_sha256: hash(JSON.stringify(editorRead.defaults)),
        endpoints_sha256: retained.sha256,
      });
      assert.deepStrictEqual(adminRead, expectedRead);
      assert.deepStrictEqual(editorRead, expectedRead);
      assert.deepStrictEqual(retained, before);
      assert(!unexpected);
    }
    await verify(original);
    await save('admin_and_editor_same_snapshot');
    const page = await admin.newPage();
    const restricted = await editor.newPage();
    stage = 'settings and unsubmitted endpoint preview';
    const panel = await settings(page, f, original, catalog);
    await settings(restricted, f, original, catalog, true);
    await creationPreview(restricted, f, original, firstPreview, catalog);
    await verify(original);
    await save('editor_read_only_settings_and_endpoint_preview_with_override');
    assert(Number.isSafeInteger(restored.revision));
    evidence.binding_sha256 = binding;
    if (mode === 'observe') {
      evidence.result = 'observed_without_write';
      await save();
      return;
    }
    assert(process.env.NEON_B7_DEFAULTS_APPROVAL_SHA256 === binding);
    const stale = await admin.newPage();
    const stalePanel = await settings(stale, f, original, catalog);
    const rejectedButton = await draftChange(stalePanel, staleDraft, original, catalog);
    const saveButton = await draftChange(panel, change, original, catalog);
    await verify(original);
    await reserveOnce(info, binding);
    await save('one_use_binding_reserved');

    let pending = false;
    let changed = false;
    async function begin(action: string, payload: ReturnType<typeof body>) {
      assert(!pending && !unexpected);
      pending = true;
      const attempt: Attempt = { action, payload };
      attempts.push(attempt);
      evidence.pending = action;
      await save();
      return attempt;
    }
    function confirmed() {
      pending = false;
      evidence.pending = null;
    }
    async function uiPatch(
      tab: Page,
      button: Locator,
      action: string,
      draft: Change,
      status: number,
    ) {
      assert(tab.url() === f.origin + '/#/projects/' + f.project_id + '/settings');
      const attempt = await begin(action, body(original, draft));
      expected = { page: tab, payload: attempt.payload };
      observed = 0;
      try {
        const [response] = await Promise.all([
          tab.waitForResponse((r) => r.url() === url && r.request().method() === 'PATCH', {
            timeout: 30000,
          }),
          button.click({ timeout: 10000 }),
        ]);
        recordResponse(attempt, response.status(), response.headers());
        await save();
        assert(!unexpected && observed === 1 && attempt.status === status);
        assert.deepStrictEqual(response.request().postDataJSON(), body(original, draft));
        return response.json();
      } finally {
        expected = undefined;
      }
    }
    async function guardedPatch(
      c: BrowserContext,
      action: string,
      payload: ReturnType<typeof body>,
      status: number,
    ) {
      const csrf = (await c.cookies(url)).find((item) => item.name === 'neon_v2_csrf');
      assert(csrf?.value);
      const attempt = await begin(action, payload);
      const response = await c.request.patch(endpoint, {
        data: payload,
        headers: { 'X-CSRF-Token': csrf.value },
        maxRedirects: 0,
        maxRetries: 0,
        timeout: 20000,
      });
      recordResponse(attempt, response.status(), response.headers());
      await save();
      assert(attempt.status === status);
      return response.json();
    }

    try {
      stage = 'one authorized settings change';
      const readback = page
        .waitForResponse((r) => r.url() === url && r.request().method() === 'GET', {
          timeout: 30000,
        })
        .catch(() => undefined);
      const saved = await uiPatch(page, saveButton, 'save_selected_default', change, 200);
      assert.deepStrictEqual(saved, proposed);
      await verify(proposed);
      changed = true;
      confirmed();
      evidence.saved = saved;
      const after = await readback;
      assert(after && after.status() === 200);
      assert.deepStrictEqual(await after.json(), proposed);
      await save('project_value_confirmed_with_existing_endpoints_unchanged');
      await expect(
        f.idle_target
          ? idlePanel(page).getByText('已保存并回读空闲策略。现有实例和默认计算资源保持不变。', {
              exact: true,
            })
          : panel.getByText('已保存并核对项目默认值。现有实例保持不变。', { exact: true }),
      ).toBeVisible();
      await checkSettings(page, proposed, catalog);
      stage = 'fresh load and editor preview';
      await settings(page, f, proposed, catalog);
      await settings(restricted, f, proposed, catalog, true);
      await creationPreview(
        restricted,
        f,
        proposed,
        f.idle_target !== undefined ? original.lifecycle : f.override,
        catalog,
      );
      await verify(proposed);
      await save('reload_and_new_endpoint_preview_follow_saved_default');

      // The editor sends the older revision as a second safeguard. Only the
      // specific permission denial counts. A CSRF failure cannot satisfy it.
      stage = 'editor permission guard';
      const denied = await guardedPatch(editor, 'editor_denial', body(original, staleDraft), 403);
      assert(denied.code === 'forbidden');
      confirmed();
      await verify(proposed);
      await save('editor_forbidden');
      stage = 'stale administrator draft';
      const conflict = await uiPatch(
        stale,
        rejectedButton,
        'stale_revision_denial',
        staleDraft,
        409,
      );
      assert(conflict.code === 'compute_defaults_changed');
      confirmed();
      await verify(proposed);
      await expect(stalePanel.getByRole('alert')).toContainText(
        f.idle_target ? '项目版本或空闲设置能力已变化' : '项目默认值或规格目录已更新',
      );
      await expect(rejectedButton).toBeDisabled();
      await readDuring(stale, f, proposed, () =>
        stalePanel.getByRole('button', { name: '放弃草稿并重新读取', exact: true }).click(),
      );
      await checkSettings(stale, proposed, catalog);
      await save('stale_revision_rejected_and_reloaded');
    } finally {
      const interrupted = stage;
      try {
        // A confirmed write can be restored once even if a UI check failed.
        // Never overwrite a newer edit or send a compensating write after an
        // unknown outcome. Two identities must still agree on the exact value.
        if (changed && !pending && !unexpected) {
          stage = 'restore approved original selection';
          await verify(proposed);
          const result = await guardedPatch(
            admin,
            'restore_original',
            body(proposed, priorSelection),
            200,
          );
          assert.deepStrictEqual(result, restored);
          await verify(restored);
          confirmed();
          evidence.restored = result;
          await save('original_sizing_idle_and_inheritance_restored_at_new_revision');
          stage = 'restored settings and fresh preview';
          await settings(page, f, restored, catalog);
          await settings(restricted, f, restored, catalog, true);
          await creationPreview(restricted, f, restored, firstPreview, catalog);
          await verify(restored);
          await save('restored_preview_and_existing_endpoint_set_confirmed');
        }
      } finally {
        if (pending || !evidence.restored) {
          evidence.recovery = 'read_only_reconciliation_required';
          evidence.interrupted = interrupted;
          // This observation never grants a new PATCH. Compare the saved
          // receipt, revision, catalog, actor and audit entry independently.
          try {
            evidence.last_read = await snapshot(admin, f);
            evidence.last_inventory = await inventory(admin, f);
          } catch {
            evidence.reconciliation = 'unavailable';
          }
          await save();
        }
      }
      stage = interrupted;
    }
    assert(!unexpected && !pending && evidence.restored && attempts.length === 4);
    evidence.result = 'settings_and_preview_confirmed_original_restored';
  } catch {
    evidence.result = 'unconfirmed';
    throw Error(
      'B7 compute defaults unconfirmed at ' +
        stage +
        '. Inspect retained evidence before any further write.',
    );
  } finally {
    evidence.finished_at = new Date().toISOString();
    try {
      await save();
    } finally {
      await Promise.all(clients.map((c) => c.close()));
    }
  }
});
