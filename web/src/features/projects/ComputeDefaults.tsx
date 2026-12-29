import { useEffect, useRef, useState } from 'react';
import { api, ApiError, route } from '../../api';
import type { Capabilities, Project, PostgresRuntime, IdlePolicy, User } from '../../api';
import {
  getProjectComputeDefaults,
  projectDefaultOptions,
  resolveProjectDefault,
  saveProjectComputeDefaults,
  saveProjectIdle,
} from '../../api/projectDefaults';
import type { DefaultSelection } from '../../api/projectDefaults';
import { canSaveDefault, openDefaults, selectDefaultPreset } from './projectDefaultDrafts';
import type { DefaultSession } from './projectDefaultDrafts';
import { PageHeading, Empty } from '../../shared/ui';
import { IdleFields, IdleImpact } from '../compute/IdleFields';
import {
  canEditIdle,
  idleDefault,
  idleIssue,
  idleLimits,
  idleReason,
  idleSummary,
  sameIdle,
} from '../compute/idlePolicy';
import { SizingFields } from '../compute/SizingFields';
import {
  birthChoices,
  computeChoiceLabel,
  computeInputHints,
  defaultBirthBounds,
  matchingComputeChoices,
  sizingSummary,
  validBirthSizing,
} from '../compute/sizing';

// Empty is the select placeholder. Keep the UI key out of the PATCH body.
const optionKey = (item: PostgresRuntime) => item.flavor_id || ':unnamed';

async function sessionActor(signal: AbortSignal) {
  const { user } = await api<{ user: User }>('/api/v1/session', { signal, cache: 'no-store' });
  signal.throwIfAborted();
  if (!user?.id) throw new Error('未能核实当前账号。');
  return user.id;
}

export function ComputeDefaults({ project }: { project: Project }) {
  const { id, org_id, source, state, postgres_version, region_id, effective_permission } = project;
  if (
    source !== 'managed' ||
    state !== 'ready' ||
    project.branch_compute_mode !== 'separate' ||
    effective_permission === 'none'
  )
    return (
      <Empty
        title="项目计算设置不可用"
        message="此功能适用于已就绪、可独立创建计算实例的托管项目。"
      />
    );
  // A permission change must unmount the editor even for the same project.
  const scope = JSON.stringify([org_id, id, postgres_version, region_id, effective_permission]);
  return <DefaultEditor key={scope} project={project} />;
}

function DefaultEditor({ project }: { project: Project }) {
  const { id, postgres_version, region_id, effective_permission } = project;
  const canEdit = effective_permission === 'admin';
  const [snapshot, setSnapshot] = useState<DefaultSession>();
  const draft = snapshot?.draft;
  const [reload, setReload] = useState(0);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [confirmReset, setConfirmReset] = useState(false);
  const [idleDraft, setIdleDraft] = useState<IdlePolicy>();
  const [confirmIdleReset, setConfirmIdleReset] = useState(false);
  const [idleNotice, setIdleNotice] = useState('');
  const keepDrafts = useRef<DefaultSession | undefined>(undefined);
  const inFlight = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    setLoading(true);
    setError('');
    setNotice('');
    setConfirmReset(false);
    setConfirmIdleReset(false);
    setIdleNotice('');
    Promise.all([
      getProjectComputeDefaults(id, signal),
      api<Capabilities>('/api/v1/capabilities', { signal, cache: 'no-store' }),
      sessionActor(signal),
    ])
      .then(([current, caps, actor]) => {
        if (signal.aborted) return;
        if (current.postgres_version !== postgres_version || current.region_id !== region_id)
          throw new Error('scope');
        const options = projectDefaultOptions(current, caps);
        const previous = keepDrafts.current;
        setSnapshot(openDefaults(actor, current, options, previous));
        if (previous?.actor === actor) {
          setNotice('已重新读取。请对照已保存的设置核对草稿。');
        } else {
          setIdleDraft(undefined);
        }
        keepDrafts.current = undefined;
      })
      .catch(() => {
        if (!signal.aborted)
          setError('暂时无法读取项目默认值或规格目录。请检查访问权限和项目状态。');
      })
      .finally(() => {
        if (!signal.aborted) setLoading(false);
      });
    return () => {
      controller.abort();
      inFlight.current?.abort();
    };
  }, [id, postgres_version, region_id, reload]);

  const current = snapshot?.current;
  const options = snapshot?.options ?? [];
  const active = options.find((item) => item.flavor_id === draft?.flavor_id);
  const busy = loading || saving;
  const sizingUnavailable =
    !!current && (!options.length || (!current.stale && !resolveProjectDefault(current, options)));
  const blocked = busy || !!error || !canEdit || confirmIdleReset || sizingUnavailable;
  const idleCap = current?.lifecycle_capability;
  const idleDefaultValue = idleDefault(idleCap);
  const idleValue = idleDraft ?? current?.lifecycle;
  const idleBlocked =
    busy ||
    !!error ||
    !canEdit ||
    confirmReset ||
    !current?.lifecycle ||
    typeof current.lifecycle_inherited !== 'boolean' ||
    !canEditIdle(idleCap);
  const canSaveIdle =
    !!idleValue &&
    !idleIssue(idleValue, idleCap) &&
    (!!current?.lifecycle_inherited || !sameIdle(current?.lifecycle, idleValue));
  const valid = !!draft && !!active && validBirthSizing(draft.autoscaling, active);
  const canSave = snapshot && canSaveDefault(snapshot);
  const suggestions =
    active && draft && !valid ? matchingComputeChoices(options, active, draft.autoscaling) : [];
  function select(item: PostgresRuntime, keep = false) {
    if (blocked || !snapshot || confirmReset) return;
    setNotice('');
    setConfirmReset(false);
    setSnapshot(selectDefaultPreset(snapshot, item, keep));
  }
  async function verifyActor(actor: string, signal: AbortSignal) {
    if ((await sessionActor(signal)) === actor) return true;
    setSnapshot(undefined);
    setIdleDraft(undefined);
    keepDrafts.current = undefined;
    setError('当前账号已更换。请重新读取项目设置。');
    return false;
  }
  async function save(selection: DefaultSelection | null) {
    if (
      !current ||
      !snapshot ||
      blocked ||
      inFlight.current ||
      (selection
        ? !canSave || selection !== draft || confirmReset
        : !confirmReset || current.inherited)
    )
      return;
    const controller = new AbortController();
    const { signal } = controller;
    inFlight.current = controller;
    setSaving(true);
    setNotice('');
    setIdleNotice('');
    try {
      if (!(await verifyActor(snapshot.actor, signal)) || signal.aborted) return;
      const result = await saveProjectComputeDefaults(current, selection);
      if (signal.aborted) return;
      if (!resolveProjectDefault(result, options)) throw new Error('catalog changed');
      setSnapshot(openDefaults(snapshot.actor, result, options));
      setConfirmReset(false);
      setNotice(
        selection
          ? '已保存并核对项目默认值。现有实例保持不变。'
          : '已恢复为随规格目录更新，现有实例保持不变。',
      );
    } catch (e) {
      if (signal.aborted) return;
      // After an ambiguous write, preserve the draft and require a fresh read before any next mutation.
      setError(
        e instanceof ApiError && e.status === 409
          ? '项目默认值或规格目录已更新。请先核对草稿，再重新读取。'
          : e instanceof ApiError && e.status === 403
            ? '只有项目管理员可以修改计算默认值。'
            : '未能确认保存结果。请先重新读取，确认当前值后再操作。',
      );
    } finally {
      inFlight.current = null;
      if (!signal.aborted) setSaving(false);
    }
  }
  async function saveIdle(selection: IdlePolicy | null) {
    if (
      !current ||
      !snapshot ||
      idleBlocked ||
      inFlight.current ||
      (selection
        ? !canSaveIdle || confirmIdleReset
        : !confirmIdleReset || current.lifecycle_inherited)
    )
      return;
    const controller = new AbortController();
    const { signal } = controller;
    inFlight.current = controller;
    setSaving(true);
    setNotice('');
    setIdleNotice('');
    try {
      if (!(await verifyActor(snapshot.actor, signal)) || signal.aborted) return;
      const result = await saveProjectIdle(current, selection);
      if (signal.aborted) return;
      // The idle-only PATCH and GET both verified unchanged sizing and catalog.
      setSnapshot({ ...snapshot, current: result });
      setIdleDraft(undefined);
      setConfirmIdleReset(false);
      setIdleNotice('已保存并回读空闲策略。现有实例和默认计算资源保持不变。');
    } catch (reason) {
      if (signal.aborted) return;
      setError(
        reason instanceof ApiError && reason.status === 403
          ? '只有项目管理员可以修改空闲策略。'
          : reason instanceof ApiError && [409, 412].includes(reason.status)
            ? '项目版本或空闲设置能力已变化。请重新读取后核对草稿。'
            : '尚未确认空闲策略写入结果。请先重新读取项目设置。',
      );
    } finally {
      inFlight.current = null;
      if (!signal.aborted) setSaving(false);
    }
  }
  function refresh(keep: boolean) {
    if (busy || inFlight.current) return;
    keepDrafts.current = keep && canEdit ? snapshot : undefined;
    setLoading(true);
    setReload((n) => n + 1);
  }
  return (
    <>
      <PageHeading
        kicker={project.name}
        title="项目设置"
        description="为之后新建的计算实例设置初始资源。创建时可单独覆盖，已受理的操作和现有实例都不受影响。"
        action={
          <a className="button" href={route(id, 'compute')}>
            管理现有实例
          </a>
        }
      />
      <section className="panel pad" aria-labelledby="project-default-heading" aria-busy={busy}>
        <div className="panel-heading">
          <h2 id="project-default-heading">默认计算资源</h2>
          <span>
            PostgreSQL {postgres_version} · {region_id}
          </span>
        </div>
        {loading && <p role="status">正在读取项目默认值与可用规格…</p>}
        {current && (
          <>
            <p data-testid="current-compute-defaults">
              {current.inherited ? '跟随目录默认值' : '项目自定义'} ·{' '}
              {sizingSummary(current.autoscaling)}
            </p>
            {current.stale && (
              <p className="form-error" role="alert">
                已保存的默认值需要重新确认。请选择当前可用的规格，或恢复为目录默认值。
              </p>
            )}
            {!canEdit ? (
              <p className="muted">
                只有项目管理员可以更改默认值。具有编辑权限的成员可以在创建时单独选配。
              </p>
            ) : (
              <>
                <div className="form-grid">
                  <label>
                    默认资源预设
                    <select
                      value={active ? optionKey(active) : ''}
                      disabled={blocked || confirmReset}
                      onChange={(e) => {
                        const choice = options.find((r) => optionKey(r) === e.currentTarget.value);
                        if (choice) select(choice);
                      }}
                    >
                      {!active && (
                        <option value="" disabled>
                          选择可用预设
                        </option>
                      )}
                      {options.map((item) => (
                        <option key={optionKey(item)} value={optionKey(item)}>
                          {computeChoiceLabel(item)}
                        </option>
                      ))}
                    </select>
                  </label>
                </div>
                {!active && draft && (
                  <p role="alert">原规格已不可用，已保留输入。请选择可用规格。</p>
                )}
                {active && draft && snapshot && (
                  <SizingFields
                    key={JSON.stringify([active.flavor_id, current.revision, reload])}
                    value={draft.autoscaling}
                    initialEditor={draft.editor}
                    limits={active.bounds}
                    memoryStep={active.memory_slot_mib}
                    birth={birthChoices(active)}
                    defaults={defaultBirthBounds(active)}
                    inputHints={computeInputHints(options, active)}
                    disabled={blocked || confirmReset}
                    onChange={(autoscaling, editor) => {
                      setSnapshot({ ...snapshot, draft: { ...draft, autoscaling, editor } });
                      setNotice('');
                    }}
                  />
                )}
                {draft?.review && snapshot && (
                  <div className="sizing-review">
                    <p role="alert">
                      项目修订号或规格目录已更新。请核对已保存值和当前草稿，再决定是否沿用。
                    </p>
                    <button
                      type="button"
                      className="button"
                      disabled={blocked || confirmReset || !valid}
                      onClick={() =>
                        setSnapshot({ ...snapshot, draft: { ...draft, review: false } })
                      }
                    >
                      已核对，沿用草稿
                    </button>
                    <button
                      type="button"
                      className="button"
                      disabled={busy || confirmReset}
                      onClick={() => setSnapshot(openDefaults(snapshot.actor, current, options))}
                    >
                      放弃资源草稿
                    </button>
                  </div>
                )}
                {suggestions.map((item) => (
                  <button
                    key={item.flavor_id}
                    className="button"
                    type="button"
                    disabled={blocked || confirmReset}
                    onClick={() => select(item, true)}
                  >
                    保留输入并切换到 {computeChoiceLabel(item)}
                  </button>
                ))}
                {confirmReset ? (
                  <div className="sizing-review">
                    <p>之后新建的计算实例将跟随目录默认值。当前的自定义默认值会被移除。</p>
                    <button
                      className="button"
                      type="button"
                      disabled={busy}
                      onClick={() => setConfirmReset(false)}
                    >
                      取消
                    </button>
                    <button
                      className="button primary"
                      type="button"
                      disabled={blocked}
                      onClick={() => void save(null)}
                    >
                      确认恢复
                    </button>
                  </div>
                ) : (
                  <div className="form-actions">
                    {!current.inherited && (
                      <button
                        className="button"
                        type="button"
                        disabled={blocked}
                        onClick={() => {
                          setConfirmReset(true);
                          setNotice('');
                        }}
                      >
                        恢复目录默认值
                      </button>
                    )}
                    <button
                      className="button primary"
                      type="button"
                      disabled={blocked || !canSave}
                      onClick={() => {
                        if (draft) void save(draft);
                      }}
                    >
                      {saving ? '正在保存并核对…' : '保存项目默认值'}
                    </button>
                  </div>
                )}
              </>
            )}
          </>
        )}
        {(error || sizingUnavailable) && (
          <div>
            <p role="alert" className="form-error">
              {error || '当前规格目录与项目默认值未对齐。请重新读取，系统不会自动换档。'}
            </p>
            <button type="button" className="button" disabled={busy} onClick={() => refresh(false)}>
              {draft || idleDraft ? '放弃草稿并重新读取' : '重新读取'}
            </button>
            {(draft || idleDraft) && (
              <button
                type="button"
                className="button"
                disabled={busy}
                onClick={() => refresh(true)}
              >
                保留草稿并重新读取
              </button>
            )}
          </div>
        )}
        {notice && <p role="status">{notice}</p>}
      </section>
      {current && (
        <section className="panel pad" aria-labelledby="project-idle-heading" aria-busy={busy}>
          <div className="panel-heading">
            <h2 id="project-idle-heading">默认空闲策略</h2>
          </div>
          <p>仅应用于之后新建的计算实例，创建时可单独覆盖。</p>
          {current.lifecycle && (
            <p data-testid="current-project-idle">
              {current.lifecycle_inherited ? '跟随平台空闲策略' : '项目空闲策略'} ·{' '}
              {idleSummary(current.lifecycle)}
            </p>
          )}
          {idleValue &&
          current.lifecycle &&
          typeof current.lifecycle_inherited === 'boolean' &&
          idleLimits(idleCap) ? (
            canEdit ? (
              <div className="lifecycle-panel">
                <IdleFields
                  capability={idleCap}
                  value={idleValue}
                  disabled={idleBlocked || confirmIdleReset}
                  onChange={(next) => {
                    setIdleDraft(next);
                    setIdleNotice('');
                  }}
                />
                <IdleImpact />
                {confirmIdleReset ? (
                  <>
                    <p>以后新建的实例将跟随平台空闲策略 · {idleSummary(idleDefaultValue)}</p>
                    <button
                      type="button"
                      className="button"
                      disabled={busy}
                      onClick={() => setConfirmIdleReset(false)}
                    >
                      取消恢复
                    </button>
                    <button
                      type="button"
                      className="button primary"
                      disabled={idleBlocked}
                      onClick={() => void saveIdle(null)}
                    >
                      确认恢复空闲策略
                    </button>
                  </>
                ) : (
                  <>
                    {!current.lifecycle_inherited && (
                      <button
                        type="button"
                        className="button"
                        disabled={idleBlocked}
                        onClick={() => {
                          setConfirmIdleReset(true);
                          setIdleNotice('');
                        }}
                      >
                        恢复平台空闲策略
                      </button>
                    )}
                    <button
                      type="button"
                      className="button primary"
                      disabled={idleBlocked || !canSaveIdle}
                      onClick={() => void saveIdle(idleValue)}
                    >
                      保存默认空闲策略
                    </button>
                    {idleDraft && (
                      <button
                        type="button"
                        className="button"
                        disabled={busy}
                        onClick={() => {
                          setIdleDraft(undefined);
                          setIdleNotice('');
                        }}
                      >
                        取消空闲设置
                      </button>
                    )}
                  </>
                )}
                {idleNotice && <p role="status">{idleNotice}</p>}
                {error && <p role="status">保存已暂停。请在默认计算资源区域重新读取项目设置。</p>}
              </div>
            ) : (
              <>
                <p>只有项目管理员可以更改默认空闲策略。</p>
                {idleReason(idleCap) && <p role="status">{idleReason(idleCap)}</p>}
              </>
            )
          ) : (
            <p role="status">当前项目未提供完整的空闲策略信息，无法修改。</p>
          )}
        </section>
      )}
    </>
  );
}
