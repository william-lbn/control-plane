import { expect, type Locator, type Page } from '@playwright/test';
import assert from 'node:assert/strict';
import type { DefaultSelection, ProjectComputeDefaults } from '../src/api/projectDefaults';
import { projectPath, type Fixture } from './compute-defaults-scope';

// The display may look identical across different revisions. Check the actual
// GET used by this tab before trusting its controls, including on re-read.
export async function readDuring(
  page: Page,
  f: Fixture,
  current: ProjectComputeDefaults,
  action: () => Promise<unknown>,
) {
  const url = f.origin + projectPath(f) + '/compute-defaults';
  const [response] = await Promise.all([
    page.waitForResponse((r) => r.url() === url && r.request().method() === 'GET', {
      timeout: 30000,
    }),
    action(),
  ]);
  assert(response.status() === 200);
  assert.deepStrictEqual(await response.json(), current);
}

export function displaySize({ autoscaling: b }: DefaultSelection) {
  const range = (low: number, high: number, scale: number) =>
    low === high ? String(low / scale) : [low / scale, high / scale].join('–');
  return (
    range(b.min_cpu_milli, b.max_cpu_milli, 1000) +
    ' vCPU / ' +
    range(b.min_memory_mib, b.max_memory_mib, 1024) +
    ' GiB'
  );
}

export async function chooseSize(form: Locator, choice: DefaultSelection) {
  const b = choice.autoscaling;
  const fixed = b.min_cpu_milli === b.max_cpu_milli && b.min_memory_mib === b.max_memory_mib;
  const mode = form.getByLabel('计算资源模式', { exact: true });
  const next = fixed ? 'fixed' : 'auto';
  if ((await mode.inputValue()) !== next) {
    await mode.selectOption(next);
    const confirmation = form.getByRole('button', {
      name: fixed ? /^切换到固定规格 · / : /^切换到自动伸缩 · /,
    });
    if (await confirmation.isVisible()) await confirmation.click();
  }
  await expect(mode).toHaveValue(next);
  async function field(name: string, value: number) {
    const input = form.getByLabel(name, { exact: true });
    if ((await input.inputValue()) !== String(value)) await input.fill(String(value));
    await expect(input).toHaveValue(String(value));
  }
  await field(fixed ? 'CPU' : '最小 CPU', b.min_cpu_milli / 1000);
  if (!fixed) await field('最大 CPU', b.max_cpu_milli / 1000);
  const manual = form.getByRole('button', { name: '手动填写内存', exact: true });
  if (await manual.isVisible()) await manual.click();
  await field(fixed ? '内存' : '最小内存', b.min_memory_mib / 1024);
  if (!fixed) await field('最大内存', b.max_memory_mib / 1024);
  await expect(form.getByLabel('计算资源摘要', { exact: true })).toHaveText(
    (fixed ? '固定规格' : '自动伸缩') + ' · ' + displaySize(choice),
  );
}

export async function creationPreview(
  page: Page,
  f: Fixture,
  current: ProjectComputeDefaults,
  draft: DefaultSelection,
) {
  const route = f.origin + '/#/projects/' + f.project_id + '/branches/' + f.branch_id;
  await page.goto(route);
  await expect(page).toHaveURL(route);
  await readDuring(page, f, current, () =>
    page.getByRole('button', { name: '＋ 添加 Compute', exact: true }).click(),
  );
  const dialog = page.getByRole('dialog', { name: '创建 Compute Endpoint', exact: true });
  await expect(dialog.getByLabel('Compute 类型', { exact: true })).toHaveValue('read_only');
  await expect(dialog.locator('.create-target code')).toHaveText(f.branch_id);
  const preset = dialog.getByLabel('Compute 规格', { exact: true });
  const submit = dialog.getByRole('button', { name: '创建并验证', exact: true });
  const original =
    (current.inherited ? '项目沿用平台默认值' : '项目默认值') +
    ' · ' +
    current.flavor_id +
    ' · ' +
    summary(current);
  async function inherited() {
    await expect(dialog.locator('strong', { hasText: '使用项目默认值' })).toBeVisible();
    await expect(dialog.getByText(original, { exact: true })).toBeVisible();
    await expect(preset).toHaveCount(0);
    await expect(submit).toBeEnabled();
  }
  // Preview only. Never press Enter or click the creation submit control.
  await inherited();
  const override = dialog.getByRole('button', { name: '仅本次自定义', exact: true });
  await expect(override).toHaveAttribute('type', 'button');
  await override.click();
  const key = (s: DefaultSelection) =>
    [current.postgres_version, current.region_id, s.flavor_id].join(':');
  await expect(preset).toHaveValue(key(current));
  await expect(dialog.getByLabel('计算资源摘要', { exact: true })).toHaveText(summary(current));
  if (current.flavor_id !== draft.flavor_id) await preset.selectOption(key(draft));
  await expect(preset).toHaveValue(key(draft));
  await chooseSize(dialog, draft);
  await expect(submit).toBeEnabled();
  const reset = dialog.getByRole('button', { name: '恢复项目默认值', exact: true });
  await expect(reset).toHaveAttribute('type', 'button');
  await reset.click();
  await inherited();
  const close = dialog.getByRole('button', { name: '关闭创建窗口', exact: true });
  await expect(close).toHaveAttribute('type', 'button');
  await close.click();
  await expect(dialog).toHaveCount(0);
}

function summary(choice: DefaultSelection) {
  const b = choice.autoscaling;
  return (
    (b.min_cpu_milli === b.max_cpu_milli && b.min_memory_mib === b.max_memory_mib
      ? '固定规格'
      : '自动伸缩') +
    ' · ' +
    displaySize(choice)
  );
}
export async function settings(
  page: Page,
  f: Fixture,
  current: ProjectComputeDefaults,
  editor = false,
) {
  const route = f.origin + '/#/projects/' + f.project_id + '/settings';
  await readDuring(page, f, current, () =>
    page.url() === route ? page.reload() : page.goto(route),
  );
  await expect(page).toHaveURL(route);
  await expect(page.getByRole('link', { name: '项目设置', exact: true })).toHaveAttribute(
    'href',
    '#/projects/' + f.project_id + '/settings',
  );
  const panel = page.getByRole('region', { name: '默认计算资源', exact: true });
  await expect(panel).toHaveAttribute('aria-busy', 'false');
  await expect(panel.getByTestId('current-compute-defaults')).toHaveText(
    (current.inherited ? '跟随目录默认值' : '项目自定义') + ' · ' + summary(current),
  );
  await expect(panel.getByRole('alert')).toHaveCount(0);
  if (editor) {
    await expect(panel.getByText(/只有项目管理员可以更改默认值/)).toBeVisible();
    await expect(panel.locator('input,select,button')).toHaveCount(0);
  } else {
    await expect(panel.getByLabel('默认资源预设')).toHaveValue(current.flavor_id);
    await expect(panel.getByLabel('计算资源摘要', { exact: true })).toHaveText(summary(current));
  }
  return panel;
}

export async function draftChange(panel: Locator, draft: DefaultSelection | null) {
  if (draft) {
    const select = panel.getByLabel('默认资源预设');
    if ((await select.inputValue()) !== draft.flavor_id) await select.selectOption(draft.flavor_id);
    await expect(select).toHaveValue(draft.flavor_id);
    await chooseSize(panel, draft);
  } else {
    const reset = panel.getByRole('button', { name: '恢复目录默认值', exact: true });
    await expect(reset).toHaveAttribute('type', 'button');
    await reset.click();
  }
  const submit = panel.getByRole('button', {
    name: draft ? '保存项目默认值' : '确认恢复',
    exact: true,
  });
  await expect(submit).toHaveAttribute('type', 'button');
  await expect(submit).toBeEnabled();
  return submit;
}
