import { placementNotice } from '../../shared/placementNotice';
import { useEffect, useRef, useState } from 'react';
import { api, ApiError, endpointPath, projectPath } from '../../api';
import type { Endpoint, Operation } from '../../api';
import { fmt, stateLabel, status, PageHeading } from '../../shared/ui';
import { useEndpointSelection } from '../../shared/useEndpointSelection';
import { newRequestKey } from '../../shared/requestKey';
import { IdleFields, IdleImpact } from './IdleFields';
import { idleSummary } from './idlePolicy';
import { recoveryNotice } from './recoveryNotice';
import { useIdleEdit } from './useIdleEdit';
import { SizingFields } from './SizingFields';
import { sizingSummary, validSizing } from './sizing';
import { savedBounds, sameBounds } from './sizingEdit';
import { useSizingEdit } from './useSizingEdit';
import type { EndpointSizing } from './sizing';
import { DeleteEndpoint } from './DeleteEndpoint';
import { availableLifecycleAction, runComputeLifecycle } from './lifecycleRequest';
import type { ComputeLifecycleIntent } from './lifecycleRequest';

export function Compute({
  projectId,
  endpoints,
  branchName,
  onChanged,
  showError,
  readOnly = false,
}: {
  projectId: string;
  endpoints: Endpoint[];
  branchName: (id: string) => string;
  onChanged: () => Promise<void>;
  showError: (error: unknown) => void;
  readOnly?: boolean;
}) {
  const [selected, setSelected] = useEndpointSelection(projectId, endpoints);
  const endpoint = endpoints.find((e) => e.id === selected) || endpoints[0];
  const [boundsVersion, setBoundsVersion] = useState<string>();
  const sizingVersion = JSON.stringify([projectId, endpoint?.id, endpoint?.version]);
  const [busy, setBusy] = useState(false);
  const lifecycleController = useRef<AbortController | null>(null);
  const lifecycleRequests = useRef(new Map<string, ComputeLifecycleIntent>());
  const [lifecycleObservation, setLifecycleObservation] = useState<{
    scope: string;
    operation: Operation;
  }>();
  const lifecycleScope = endpoint ? JSON.stringify([projectId, endpoint.id]) : '';
  const pendingLifecycle = lifecycleRequests.current.get(lifecycleScope);
  const lifecycleAction = pendingLifecycle?.action ?? availableLifecycleAction(endpoint);
  const observedLifecycle =
    lifecycleObservation?.scope === lifecycleScope ? lifecycleObservation.operation : undefined;
  const [deleting, setDeleting] = useState<Endpoint | null>(null);
  useEffect(() => () => lifecycleController.current?.abort(), []);
  useEffect(() => {
    if (!endpoint) return;
    setBoundsVersion(sizingVersion);
  }, [sizingVersion]);
  const sizingPath = endpoint ? endpointPath(projectId, endpoint.id) + '/sizing' : '';
  const [sizingResult, setSizingResult] = useState<{
    version: string;
    result?: EndpointSizing;
    error?: string;
  }>();
  useEffect(() => {
    if (!sizingPath) return;
    const controller = new AbortController();
    api<EndpointSizing>(sizingPath, { signal: controller.signal }).then(
      (result) => {
        if (!controller.signal.aborted) setSizingResult({ version: sizingVersion, result });
      },
      (error) => {
        if (!controller.signal.aborted)
          setSizingResult({
            version: sizingVersion,
            error: error instanceof Error ? error.message : '无法读取规格',
          });
      },
    );
    return () => controller.abort();
  }, [sizingPath, sizingVersion]);
  const current = sizingResult?.version === sizingVersion && boundsVersion === sizingVersion;
  const sizing = current ? sizingResult?.result : undefined;
  const sizingError = current ? sizingResult?.error : undefined;
  const edit = useSizingEdit(projectId, endpoint, onChanged, setBusy);
  const idle = useIdleEdit(
    projectId,
    endpoint,
    busy || readOnly || !edit.ready || !!edit.pending || !!pendingLifecycle,
    setBusy,
    onChanged,
  );
  const recovery = recoveryNotice(idle.current, !!pendingLifecycle, readOnly);
  const bounds = edit.value;
  const next = savedBounds(bounds);
  const changed = !!(next && edit.baseline && !sameBounds(next, edit.baseline));
  const frozen =
    busy ||
    readOnly ||
    !edit.ready ||
    !!edit.pending ||
    !!pendingLifecycle ||
    idle.pending ||
    endpoint?.state !== 'active';
  const canSaveSizing =
    changed &&
    next &&
    endpoint?.state === 'active' &&
    endpoint.workload_kind === 'neonvm' &&
    (sizing?.kind === 'managed'
      ? validSizing(next, sizing.bounds, sizing.memory_slot_mib, sizing.memory_targets_mib, true)
      : sizing?.kind === 'legacy');
  const [reset, setReset] = useState(0);
  async function changeLifecycle() {
    if (
      !endpoint ||
      !lifecycleAction ||
      (lifecycleAction === 'resume' && recovery.blockNewResume) ||
      busy ||
      readOnly ||
      idle.pending ||
      lifecycleController.current
    )
      return;
    const controller = new AbortController();
    lifecycleController.current = controller;
    const target = endpointPath(projectId, endpoint.id);
    const action = lifecycleAction;
    setBusy(true);
    try {
      let intent = lifecycleRequests.current.get(lifecycleScope);
      if (!intent) {
        intent = {
          projectId,
          endpointId: endpoint.id,
          action,
          version: endpoint.version,
          key: newRequestKey(),
        };
        lifecycleRequests.current.set(lifecycleScope, intent);
      }
      const final = await runComputeLifecycle({
        intent,
        signal: controller.signal,
        submit: (headers, signal) =>
          api(`${target}/${action}`, { method: 'POST', headers, signal }),
        read: (id, signal) =>
          api(`${projectPath(projectId)}/operations/${encodeURIComponent(id)}`, { signal }),
        onValue: (operation) => setLifecycleObservation({ scope: lifecycleScope, operation }),
      });
      if (!final) throw new Error('等待操作结果超时，可以继续查询原操作。');
      if (final.state !== 'succeeded') {
        const message = final.state === 'cancelled' ? '操作已取消' : '操作失败';
        const detail = placementNotice(final) || final.error_message;
        throw new Error(detail || `${message}，请查看操作记录。`);
      }
      await onChanged();
      lifecycleRequests.current.delete(lifecycleScope);
    } catch (error) {
      if (controller.signal.aborted) return;
      const intent = lifecycleRequests.current.get(lifecycleScope);
      if (error instanceof ApiError && error.status === 412 && intent && !intent.operationId) {
        lifecycleRequests.current.delete(lifecycleScope);
        try {
          await onChanged();
        } catch (refreshError) {
          showError(refreshError);
          return;
        }
      }
      showError(error);
    } finally {
      lifecycleController.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  }
  return (
    <>
      <PageHeading
        kicker="PROJECT / COMPUTE"
        title="Compute"
        description="查看真实 NeonVM 状态，调整自动纵向伸缩边界。"
      />
      <div className="selector-row">
        <label>
          选择 Endpoint
          <select
            disabled={busy}
            value={endpoint?.id || ''}
            onChange={(e) => setSelected(e.target.value)}
          >
            {endpoints.map((e) => (
              <option key={e.id} value={e.id}>
                {branchName(e.branch_id)} · {e.endpoint_type === 'read_only' ? '只读' : '读写'} ·{' '}
                {e.selector}
              </option>
            ))}
          </select>
        </label>
      </div>
      {!endpoint && (
        <section className="panel pad">
          <h2>分支数据已保留，当前没有 Compute</h2>
          <p className="muted">
            添加 Compute 后可以重新连接数据库。新的 Compute 使用新的连接地址。
          </p>
        </section>
      )}
      {endpoint && (
        <>
          <div className="stats-grid">
            <div className="stat-card">
              <small>工作负载状态</small>
              <strong>{stateLabel(endpoint.observed_state)}</strong>
              <span>{endpoint.runtime.phase || endpoint.workload_kind}</span>
            </div>
            {endpoint.sql_admission && (
              <div className="stat-card">
                <small>新 SQL 连接准入</small>
                <strong>
                  {endpoint.sql_admission.state === 'blocked'
                    ? '已受限'
                    : endpoint.sql_admission.state === 'no_recorded_closure'
                      ? '无关闭记录'
                      : '尚未确认'}
                </strong>
                {endpoint.sql_admission.reason === 'idle_source_unconfirmed' && (
                  <span>Owner 未能确认资源状态</span>
                )}
              </div>
            )}
            <div className="stat-card">
              <small>VM 报告的 CPU</small>
              <strong>
                {endpoint.runtime.reported_cpu_milli == null
                  ? '—'
                  : `${endpoint.runtime.reported_cpu_milli / 1000} vCPU`}
              </strong>
              <span>
                配置目标{' '}
                {endpoint.runtime.cpu_milli == null
                  ? '—'
                  : endpoint.runtime.cpu_milli / 1000 + ' vCPU'}
              </span>
            </div>
            <div className="stat-card">
              <small>VM 报告的内存</small>
              <strong>
                {endpoint.runtime.reported_memory_mib == null
                  ? '—'
                  : `${endpoint.runtime.reported_memory_mib / 1024} GiB`}
              </strong>
              <span>
                配置目标{' '}
                {endpoint.runtime.memory_mib == null
                  ? '—'
                  : endpoint.runtime.memory_mib / 1024 + ' GiB'}
              </span>
            </div>
            <div className="stat-card">
              <small>配置版本</small>
              <strong>v{endpoint.version}</strong>
              <span>{endpoint.runtime.node_name || '节点未知'}</span>
            </div>
          </div>
          <div className="two-col">
            <section className="panel pad">
              <div className="panel-heading">
                <h2>计算规格与伸缩范围</h2>
                {status(endpoint.observed_state)}
              </div>
              {!bounds || !edit.baseline ? (
                <p className="muted" role="status">
                  缺少已保存的规格，请刷新后再调整。
                </p>
              ) : sizing?.kind === 'managed' ? (
                <SizingFields
                  key={sizingVersion + reset}
                  value={bounds}
                  limits={sizing.bounds}
                  memoryStep={sizing.memory_slot_mib}
                  memoryTargets={sizing.memory_targets_mib}
                  cpuLocked
                  disabled={frozen}
                  onChange={edit.change}
                />
              ) : sizing?.kind === 'legacy' ? (
                <>
                  <p className="muted">
                    此旧版实例未提供动态规格目录。请按原实例支持的单位和组合填写，服务端会校验边界。
                    旧 VM 创建时的下限不可原地降低。
                  </p>
                  <div className="form-grid">
                    {(
                      [
                        ['min_cpu_milli', '最小 CPU', 'mCPU'],
                        ['max_cpu_milli', '最大 CPU', 'mCPU'],
                        ['min_memory_mib', '最小内存', 'MiB'],
                        ['max_memory_mib', '最大内存', 'MiB'],
                      ] as const
                    ).map(([field, label, unit]) => (
                      <label key={field}>
                        {label}（{unit}）
                        <input
                          type="number"
                          step="1"
                          aria-label={label}
                          disabled={frozen}
                          value={Number.isFinite(bounds[field]) ? bounds[field] : ''}
                          onChange={(event) =>
                            edit.change({ ...bounds, [field]: event.currentTarget.valueAsNumber })
                          }
                        />
                      </label>
                    ))}
                  </div>
                  {!next && <p role="alert">请填写正整数，最小值不能超过最大值。</p>}
                </>
              ) : (
                <p className="muted" role="status">
                  {sizingError || (sizing ? '此实例未提供在线规格调整。' : '正在读取实例规格…')}
                </p>
              )}
              {endpoint.state !== 'active' && <p role="status">实例运行后才能调整规格。</p>}
              {edit.baseline && (
                <div className="sizing-review">
                  <p>
                    已保存 · v{endpoint.version} · {sizingSummary(edit.baseline)}
                  </p>
                  {next && changed && <p>调整后 · {sizingSummary(next)}</p>}
                  {edit.changedVersion && (
                    <p role="alert">配置版本已变化，已保留输入。请核对后再保存。</p>
                  )}
                  <p id="sizing-impact" className="sizing-impact">
                    提高边界可能增加资源消耗。调整可能重启实例并中断连接，请先保存工作。
                    本次仅修改所选实例，空闲缩零策略单独保存。
                  </p>
                </div>
              )}
              {edit.message && <p role="status">{edit.message}</p>}
              {edit.pending && (
                <p role="status">
                  原调整 · v{edit.pending.version} · {sizingSummary(edit.pending.after)}
                  {edit.pending.operation ? (
                    <code>{edit.pending.operation}</code>
                  ) : (
                    ' · 等待确认受理'
                  )}
                </p>
              )}
              <button
                className="button primary"
                aria-describedby={edit.baseline ? 'sizing-impact' : undefined}
                disabled={
                  edit.pending
                    ? busy || (readOnly && !edit.pending.operation)
                    : frozen || !canSaveSizing
                }
                onClick={edit.save}
              >
                {edit.pending
                  ? edit.pending.operation
                    ? '继续查询原调整'
                    : '核对原调整请求'
                  : '保存伸缩范围'}
              </button>
              {edit.ready && !edit.pending && edit.baseline && (!next || changed) && (
                <button
                  className="button"
                  disabled={busy}
                  onClick={() => {
                    edit.change();
                    setReset((value) => value + 1);
                  }}
                >
                  取消调整
                </button>
              )}
            </section>
            <section className="panel pad">
              <div className="panel-heading">
                <h2>运行信息</h2>
              </div>
              <div className="detail-row">
                <span>Endpoint Selector</span>
                <code>{endpoint.selector}</code>
              </div>
              <div className="detail-row">
                <span>计算类型</span>
                <strong>
                  {endpoint.endpoint_type === 'read_only' ? '只读副本' : '读写主节点'}
                </strong>
              </div>
              <div className="detail-row">
                <span>Workload</span>
                <code>{endpoint.workload_kind}</code>
              </div>
              <div className="detail-row">
                <span>VM Pod</span>
                <code>{endpoint.runtime.pod_name || '—'}</code>
              </div>
              <div className="detail-row">
                <span>最近观测</span>
                <span>{fmt(endpoint.runtime.observed_at)}</span>
              </div>
              {idle.current && idle.value && (
                <div className="lifecycle-panel" role="group" aria-label="实例空闲策略">
                  <p>
                    <strong>空闲自动暂停</strong>
                  </p>
                  <p>
                    已保存 · v{idle.current.version} · {idleSummary(idle.current)}
                  </p>
                  <IdleFields
                    capability={idle.current.lifecycle_capability}
                    value={idle.value}
                    disabled={idle.disabled}
                    onChange={idle.change}
                  />
                  <IdleImpact />
                  {recovery.text && <p role="status">{recovery.text}</p>}
                  <p>本次只修改当前实例。实际暂停和唤醒请查看工作负载状态与连接记录。</p>
                  {idle.message && <p role="status">{idle.message}</p>}
                  {idle.pending ? (
                    <button
                      className="button"
                      type="button"
                      disabled={busy}
                      onClick={() => void idle.submit(true)}
                    >
                      重新读取空闲策略
                    </button>
                  ) : (
                    <>
                      {idle.review ? (
                        <>
                          <p role="alert">
                            配置版本已变化或原写入未确认。请对照已保存的设置重新确认草稿。
                          </p>
                          <button
                            type="button"
                            className="button"
                            disabled={busy || readOnly}
                            onClick={() => idle.reset(true)}
                          >
                            保留输入并继续编辑
                          </button>
                        </>
                      ) : (
                        <button
                          className="button"
                          type="button"
                          disabled={!idle.canSave}
                          onClick={() => void idle.submit(false)}
                        >
                          保存生命周期策略
                        </button>
                      )}
                      {idle.changed && (
                        <button
                          className="button"
                          type="button"
                          disabled={busy}
                          onClick={() => idle.reset(false)}
                        >
                          取消空闲设置
                        </button>
                      )}
                    </>
                  )}
                </div>
              )}
              {lifecycleAction && (
                <div className="lifecycle-panel" role="group" aria-label="手动暂停与唤醒">
                  <button
                    className="button"
                    disabled={
                      readOnly ||
                      busy ||
                      !!edit.pending ||
                      idle.pending ||
                      (lifecycleAction === 'resume' && recovery.blockNewResume)
                    }
                    onClick={changeLifecycle}
                  >
                    {pendingLifecycle
                      ? pendingLifecycle.operationId
                        ? '继续查询原操作'
                        : '确认原请求'
                      : lifecycleAction === 'suspend'
                        ? '现在缩到 0'
                        : '唤醒 Compute'}
                  </button>
                  {lifecycleAction === 'resume' && !recovery.blockNewResume && (
                    <p>唤醒操作成功后，使用原连接地址重新连接。</p>
                  )}
                  {pendingLifecycle?.operationId && (
                    <p aria-live="polite">
                      <code>{pendingLifecycle.operationId}</code>{' '}
                      {observedLifecycle ? status(observedLifecycle.state) : '已受理'}
                    </p>
                  )}
                </div>
              )}
            </section>
          </div>
          <section className="panel pad">
            <div className="panel-heading">
              <div>
                <h2>删除 Compute</h2>
                <p className="muted">关闭此计算地址并回收运行资源，保留分支数据和其他 Compute。</p>
              </div>
              <button
                className="button danger"
                disabled={
                  readOnly ||
                  busy ||
                  !!edit.pending ||
                  idle.pending ||
                  !['active', 'suspended', 'error'].includes(endpoint.state) ||
                  endpoint.workload_kind !== 'neonvm'
                }
                onClick={() => setDeleting(endpoint)}
              >
                删除此 Compute
              </button>
            </div>
          </section>
        </>
      )}
      {deleting && (
        <DeleteEndpoint
          projectId={projectId}
          endpoint={deleting}
          onDeleted={onChanged}
          onClose={() => setDeleting(null)}
        />
      )}
    </>
  );
}
