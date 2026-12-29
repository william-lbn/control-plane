import { expect, test, type BrowserContext, type Locator, type Page } from '@playwright/test';
import assert from 'node:assert/strict';
import { mkdir, rename, writeFile } from 'node:fs/promises';
import path from 'node:path';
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
  sameChoice,
} from './compute-defaults-scope';
import { creationPreview, draftChange, readDuring, settings } from './compute-defaults-form';
import type { DefaultSelection, ProjectComputeDefaults } from '../src/api/projectDefaults';

// Select this spec alone in a fresh live evidence directory. The protected
// NEON_B7_DEFAULTS_FIXTURE names an absolute mode 0600 JSON file shaped as
// Fixture in compute-defaults-scope.ts. Set NEON_E2E_BASE_URL to the exact
// authorized 228 Console HTTPS origin. Use a dedicated, quiescent project,
// an existing writer and two independent protected Console storage states.
// No passwords, SQL, endpoint creation or cleanup. Use valid, distinct target
// and override sizes from the live catalog, with target unlike the original.
// The default observe pass emits a proposed binding, never permission to act.
// Only a separate approval for the exact settings exercise may supply both
// NEON_B7_DEFAULTS_MODE=change-restore and NEON_B7_DEFAULTS_APPROVAL_SHA256.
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
  const attempts: { action: string; status?: number; request_id?: string }[] = [];
  const evidence: Record<string, unknown> = {
    mode,
    checks,
    attempts,
    result: 'incomplete',
    endpoint_creation: 'not_exercised',
    sql: 'not_exercised',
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
    assert(mode === 'observe' || mode === 'change-restore');
    assert(
      info.project.use.trace === 'off' &&
        info.project.use.video === 'off' &&
        info.project.use.screenshot === 'off',
    );
    const { f, scope } = await loadFixture(fixture!, baseURL);
    const endpoint = projectPath(f) + '/compute-defaults';
    const url = f.origin + endpoint;
    let unexpected = false;
    let expectedPage: Page | undefined;
    let observed = 0;
    async function client(actor: 'admin' | 'editor') {
      const context = await browser.newContext({
        baseURL: f.origin,
        storageState: await consoleState(f, actor),
        locale: 'zh-CN',
        viewport: { width: 1536, height: 1024 },
      });
      clients.push(context);
      // Observe live requests without replacing, aborting or modifying any of them.
      context.on('request', (r) => {
        if (['GET', 'HEAD', 'OPTIONS'].includes(r.method())) return;
        if (
          actor === 'admin' &&
          expectedPage &&
          r.method() === 'PATCH' &&
          r.url() === url &&
          !r.serviceWorker() &&
          r.frame().page() === expectedPage
        ) {
          observed++;
          if (observed !== 1) unexpected = true;
        } else unexpected = true;
      });
      return context;
    }
    stage = 'verified site, permissions and existing endpoint set';
    const admin = await client('admin');
    const editor = await client('editor');
    const original = await identify(admin, f, 'admin');
    const before = await inventory(admin, f);
    const binding = guard(f, original, before);
    const proposed = {
      ...original,
      ...f.target,
      inherited: false,
      revision: original.revision + 1,
    };
    const restored = { ...original, revision: original.revision + 2 };
    const priorSelection = original.inherited
      ? null
      : { flavor_id: original.flavor_id, autoscaling: original.autoscaling };
    Object.assign(evidence, {
      scope,
      origin_sha256: hash(f.origin),
      cluster_id: f.cluster_id,
      original,
      existing_endpoints: before,
      target: f.target,
      override: f.override,
      binding_sha256: binding,
    });
    async function verify(want: ProjectComputeDefaults) {
      assert(!unexpected);
      assert.deepStrictEqual(await identify(admin, f, 'admin'), want);
      assert.deepStrictEqual(await identify(editor, f, 'editor'), want);
      assert.deepStrictEqual(await inventory(admin, f), before);
      assert(!unexpected);
    }
    await verify(original);
    await save('admin_and_editor_same_snapshot');
    const page = await admin.newPage();
    const restricted = await editor.newPage();
    stage = 'settings and unsubmitted endpoint preview';
    const panel = await settings(page, f, original);
    await settings(restricted, f, original, true);
    await creationPreview(
      restricted,
      f,
      original,
      sameChoice(original, f.target) ? f.override : f.target,
    );
    await verify(original);
    await save('editor_read_only_settings_and_endpoint_preview_with_override');
    if (mode === 'observe') {
      evidence.result = 'observed_without_write';
      await save();
      return;
    }
    assert(!sameChoice(original, f.target) && Number.isSafeInteger(restored.revision));
    assert(process.env.NEON_B7_DEFAULTS_APPROVAL_SHA256 === binding);
    const stale = await admin.newPage();
    const stalePanel = await settings(stale, f, original);
    const staleDraft = original.inherited
      ? { flavor_id: original.flavor_id, autoscaling: original.autoscaling }
      : null;
    const rejectedButton = await draftChange(stalePanel, staleDraft);
    const saveButton = await draftChange(panel, f.target);
    await verify(original);
    await reserveOnce(info, binding);
    await save('one_use_binding_reserved');

    let pending = false;
    let changed = false;
    async function begin(action: string) {
      assert(!pending && !unexpected);
      pending = true;
      const attempt: { action: string; status?: number; request_id?: string } = { action };
      attempts.push(attempt);
      evidence.pending = action;
      await save();
      return attempt;
    }
    function confirmed() {
      pending = false;
      evidence.pending = null;
    }
    const body = (d: ProjectComputeDefaults, selection: DefaultSelection | null) => ({
      revision: d.revision,
      catalog_version: d.catalog_version,
      ...(selection ?? { inherited: true }),
    });
    async function uiPatch(
      tab: Page,
      button: Locator,
      action: string,
      draft: DefaultSelection | null,
      status: number,
    ) {
      assert(tab.url() === f.origin + '/#/projects/' + f.project_id + '/settings');
      const attempt = await begin(action);
      expectedPage = tab;
      observed = 0;
      try {
        const [response] = await Promise.all([
          tab.waitForResponse((r) => r.url() === url && r.request().method() === 'PATCH', {
            timeout: 30000,
          }),
          button.click({ timeout: 10000 }),
        ]);
        attempt.status = response.status();
        attempt.request_id = response.headers()['x-request-id'];
        await save();
        assert(!unexpected && observed === 1 && attempt.status === status);
        assert.deepStrictEqual(response.request().postDataJSON(), body(original, draft));
        return response.json();
      } finally {
        expectedPage = undefined;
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
      const attempt = await begin(action);
      const response = await c.request.patch(endpoint, {
        data: payload,
        headers: { 'X-CSRF-Token': csrf.value },
        maxRedirects: 0,
        maxRetries: 0,
        timeout: 20000,
      });
      attempt.status = response.status();
      attempt.request_id = response.headers()['x-request-id'];
      await save();
      assert(attempt.status === status);
      return response.json();
    }

    try {
      stage = 'one authorized settings change';
      const saved = await uiPatch(page, saveButton, 'save_selected_default', f.target, 200);
      assert.deepStrictEqual(saved, proposed);
      await verify(proposed);
      changed = true;
      confirmed();
      await save('project_value_confirmed_with_existing_endpoints_unchanged');
      await expect(
        panel.getByText('已保存并核对项目默认值。现有实例保持不变。', { exact: true }),
      ).toBeVisible();
      stage = 'fresh load and editor preview';
      await settings(page, f, proposed);
      await settings(restricted, f, proposed, true);
      await creationPreview(restricted, f, proposed, f.override);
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
      await expect(stalePanel.getByRole('alert')).toContainText('项目默认值或规格目录已更新');
      await expect(rejectedButton).toBeDisabled();
      await readDuring(stale, f, proposed, () =>
        stalePanel.getByRole('button', { name: '放弃草稿并重新读取', exact: true }).click(),
      );
      await expect(stalePanel).toHaveAttribute('aria-busy', 'false');
      await expect(stalePanel.getByRole('alert')).toHaveCount(0);
      await expect(stalePanel.getByLabel('默认资源预设')).toHaveValue(proposed.flavor_id);
      await expect(stalePanel.getByTestId('current-compute-defaults')).toHaveText(
        (await panel.getByTestId('current-compute-defaults').innerText()).trim(),
      );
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
          evidence.restored = restored;
          await save('original_source_and_sizing_restored_at_new_revision');
          await settings(page, f, restored);
          await creationPreview(restricted, f, restored, f.target);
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
