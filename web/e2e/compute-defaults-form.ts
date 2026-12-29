import { expect, type Locator, type Page } from '@playwright/test';
import assert from 'node:assert/strict';
import type { IdlePolicy, LifecycleCapability } from '../src/api';
import type { DefaultSelection } from '../src/api/projectDefaults';
import {
  projectPath,
  type Fixture,
  type Change,
  type Snapshot,
  type Catalog,
} from './compute-defaults-scope';

// The display may look identical across different revisions. Check the actual
// GET used by this tab before trusting its controls, including on re-read.
export async function readDuring(
  page: Page,
  f: Fixture,
  current: Snapshot,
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

function range(low: number, high: number, scale: number) {
  return low === high ? String(low / scale) : [low / scale, high / scale].join('–');
}

function displaySize({ autoscaling: b }: DefaultSelection) {
  return (
    range(b.min_cpu_milli, b.max_cpu_milli, 1000) +
    ' vCPU / ' +
    range(b.min_memory_mib, b.max_memory_mib, 1024) +
    ' GiB'
  );
}

async function checkCpu(form: Locator, choice: DefaultSelection, catalog: Catalog) {
  const q = catalog.get(choice.flavor_id);
  assert(q);
  const step = q.cpu_step_milli;
  const b = choice.autoscaling;
  const lo = b.min_cpu_milli;
  const hi = b.max_cpu_milli;
  const fixed = lo === hi && b.min_memory_mib === b.max_memory_mib;
  async function field(name: string, amount: number) {
    const input = form.getByLabel(name, { exact: true });
    await expect(input).toHaveValue(String(amount / 1000));
    await expect(input).toHaveAttribute('step', String(step / 1000));
  }
  await field(fixed ? 'CPU' : '最小 CPU', lo);
  if (!fixed) await field('最大 CPU', hi);
  const tracks: [string, number, number, number][] = fixed
    ? [['固定算力', q.floor, q.max, lo]]
    : [
        ['起步算力', q.min, hi, lo],
        ['算力上限', Math.max(q.floor, lo), q.max, hi],
      ];
  for (const [name, min, max, amount] of tracks) {
    const track = form.getByRole('slider', { name, exact: true });
    if (min === max) await expect(track).toHaveCount(0);
    else {
      await expect(track).toHaveValue(String(amount));
      await expect(track).toHaveAttribute('min', String(min));
      await expect(track).toHaveAttribute('max', String(max));
      await expect(track).toHaveAttribute('step', String(step));
    }
  }
}

async function chooseSize(form: Locator, choice: DefaultSelection, catalog: Catalog) {
  const b = choice.autoscaling;
  const fixed = b.min_cpu_milli === b.max_cpu_milli && b.min_memory_mib === b.max_memory_mib;
  const mode = form.getByLabel('计算资源模式', { exact: true });
  const next = fixed ? 'fixed' : 'auto';
  if ((await mode.inputValue()) !== next) {
    await mode.selectOption(next);
    const confirmation = form.getByRole('button', {
      name: fixed ? /^切换到固定规格 · / : /^切换到自动伸缩 · /,
    });
    if (await confirmation.isVisible()) {
      await expect(confirmation).toHaveAttribute('type', 'button');
      await confirmation.click();
    }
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
  if (await manual.isVisible()) {
    await expect(manual).toHaveAttribute('type', 'button');
    await manual.click();
  }
  await field(fixed ? '内存' : '最小内存', b.min_memory_mib / 1024);
  if (!fixed) await field('最大内存', b.max_memory_mib / 1024);
  await checkCpu(form, choice, catalog);
  await expect(form.getByLabel('计算资源摘要', { exact: true })).toHaveText(
    (fixed ? '固定规格' : '自动伸缩') + ' · ' + displaySize(choice),
  );
}

function idleText(value: IdlePolicy) {
  return (
    (value.scale_to_zero ? '已配置自动暂停 · 空闲 ' : '不自动暂停 · 超时值 ') +
    value.idle_timeout_seconds +
    ' 秒'
  );
}
async function idleFields(
  form: Locator,
  value: IdlePolicy,
  cap: LifecycleCapability,
  edit = false,
) {
  const toggle = form.getByLabel('空闲自动缩到 0', { exact: true });
  const seconds = form.getByLabel('空闲秒数', { exact: true });
  await expect(seconds).toHaveAttribute('min', String(cap.min_idle_timeout_seconds));
  await expect(seconds).toHaveAttribute('max', String(cap.max_idle_timeout_seconds));
  await expect(seconds).toHaveAttribute('step', String(cap.step_seconds));
  if (cap.enabled) await expect(toggle).toBeEnabled();
  else await expect(toggle).toBeDisabled();
  if (edit) {
    if ((await toggle.isChecked()) !== value.scale_to_zero)
      await toggle.setChecked(value.scale_to_zero);
    if ((await seconds.inputValue()) !== String(value.idle_timeout_seconds))
      await seconds.fill(String(value.idle_timeout_seconds));
  }
  await expect(toggle).toBeChecked({ checked: value.scale_to_zero });
  await expect(seconds).toHaveValue(String(value.idle_timeout_seconds));
  await expect(form.getByText('调整后 · ' + idleText(value), { exact: true })).toBeVisible();
}
export function idlePanel(page: Page) {
  return page.getByRole('region', { name: '默认空闲策略', exact: true });
}
async function checkIdle(page: Page, current: Snapshot, editor = false) {
  const area = idlePanel(page);
  await expect(area).toHaveAttribute('aria-busy', 'false');
  await expect(area.getByTestId('current-project-idle')).toHaveText(
    (current.lifecycle_inherited ? '跟随平台空闲策略' : '项目空闲策略') +
      ' · ' +
      idleText(current.lifecycle),
  );
  if (editor) {
    await expect(
      area.getByText('只有项目管理员可以更改默认空闲策略。', { exact: true }),
    ).toBeVisible();
    await expect(area.locator('input,select,button')).toHaveCount(0);
  } else await idleFields(area, current.lifecycle, current.lifecycle_capability);
}
async function previewButton(form: Locator, name: string) {
  const button = form.getByRole('button', { name, exact: true });
  await expect(button).toHaveAttribute('type', 'button');
  await button.click();
}

export async function creationPreview(
  page: Page,
  f: Fixture,
  current: Snapshot,
  draft: DefaultSelection | IdlePolicy,
  catalog: Catalog,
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
  const idle = dialog.getByRole('group', { name: '新实例空闲策略', exact: true });
  async function inheritedIdle() {
    await expect(
      idle.getByText('项目空闲策略 · ' + idleText(current.lifecycle), { exact: true }),
    ).toBeVisible();
    await expect(
      idle.getByText('本次继承项目空闲策略。调整计算规格不会更改此选择。', { exact: true }),
    ).toBeVisible();
    await expect(idle.locator('input')).toHaveCount(0);
  }
  async function inherited() {
    await inheritedIdle();
    await expect(dialog.locator('strong', { hasText: '使用项目默认值' })).toBeVisible();
    await expect(dialog.getByText(original, { exact: true })).toBeVisible();
    await expect(preset).toHaveCount(0);
    await expect(submit).toBeEnabled();
  }
  // Preview only. Never press Enter or click the creation submit control.
  await inherited();
  if ('scale_to_zero' in draft) {
    await previewButton(idle, '仅本次设置空闲策略');
    await idleFields(idle, current.lifecycle, current.lifecycle_capability);
    await idleFields(idle, draft, current.lifecycle_capability, true);
    await expect(dialog.getByText(original, { exact: true })).toBeVisible();
    await expect(preset).toHaveCount(0);
    await expect(submit).toBeEnabled();
    await previewButton(idle, '恢复继承空闲策略');
  } else {
    await previewButton(dialog, '仅本次自定义');
    const key = (s: DefaultSelection) =>
      [current.postgres_version, current.region_id, s.flavor_id].join(':');
    await expect(preset).toHaveValue(key(current));
    await expect(dialog.getByLabel('计算资源摘要', { exact: true })).toHaveText(summary(current));
    if (current.flavor_id !== draft.flavor_id) await preset.selectOption(key(draft));
    await expect(preset).toHaveValue(key(draft));
    await chooseSize(dialog, draft, catalog);
    await inheritedIdle();
    await expect(submit).toBeEnabled();
    await previewButton(dialog, '恢复项目默认值');
  }
  await inherited();
  await previewButton(dialog, '关闭创建窗口');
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
  current: Snapshot,
  catalog: Catalog,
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
  return checkSettings(page, current, catalog, editor);
}
export async function checkSettings(
  page: Page,
  current: Snapshot,
  catalog: Catalog,
  editor = false,
) {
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
    await checkCpu(panel, current, catalog);
    const b = current.autoscaling;
    const fixed = b.min_cpu_milli === b.max_cpu_milli && b.min_memory_mib === b.max_memory_mib;
    const memory = panel.getByLabel(fixed ? '内存' : '内存伸缩范围', { exact: true });
    await expect(memory.locator('option:checked')).toHaveText(
      range(b.min_memory_mib, b.max_memory_mib, 1024),
    );
    await expect(panel.getByLabel('默认资源预设')).toHaveValue(current.flavor_id);
    await expect(panel.getByLabel('计算资源摘要', { exact: true })).toHaveText(summary(current));
  }
  await checkIdle(page, current, editor);
  return panel;
}

export async function draftChange(
  panel: Locator,
  change: Change,
  current: Snapshot,
  catalog: Catalog,
) {
  if (change.group === 'idle') {
    const area = idlePanel(panel.page());
    if (change.value) await idleFields(area, change.value, current.lifecycle_capability, true);
    else await previewButton(area, '恢复平台空闲策略');
    const save = area.getByRole('button', {
      name: change.value ? '保存默认空闲策略' : '确认恢复空闲策略',
      exact: true,
    });
    await expect(save).toHaveAttribute('type', 'button');
    await expect(save).toBeEnabled();
    return save;
  }
  const draft = change.value;
  if (draft) {
    const select = panel.getByLabel('默认资源预设');
    if ((await select.inputValue()) !== draft.flavor_id) await select.selectOption(draft.flavor_id);
    await expect(select).toHaveValue(draft.flavor_id);
    await chooseSize(panel, draft, catalog);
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
