import { useEffect, useRef, useState } from 'react';
import { api, ApiError, endpointPath, projectPath } from '../../api';
import type { Endpoint, Operation } from '../../api';
import { fmt, stateLabel, status, PageHeading } from '../../shared/ui';
import { useEndpointSelection } from '../../shared/useEndpointSelection';
import { newRequestKey } from '../../shared/requestKey';
import { SizingFields } from './SizingFields';
import { validSizing } from './sizing';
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
  const [minCPU, setMinCPU] = useState(1000);
  const [maxCPU, setMaxCPU] = useState(2000);
  const [minMem, setMinMem] = useState(1024);
  const [maxMem, setMaxMem] = useState(3072);
  const [scaleToZero, setScaleToZero] = useState(false);
  const [idleTimeout, setIdleTimeout] = useState(300);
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
    setMinCPU(endpoint.min_cpu_milli ?? 1000);
    setMaxCPU(endpoint.max_cpu_milli ?? 2000);
    setMinMem(endpoint.min_memory_mib ?? 1024);
    setMaxMem(endpoint.max_memory_mib ?? 3072);
    setScaleToZero(endpoint.scale_to_zero || false);
    setIdleTimeout(endpoint.idle_timeout_seconds || 300);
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
  const hasBounds =
    endpoint?.min_cpu_milli != null &&
    endpoint.max_cpu_milli != null &&
    endpoint.min_memory_mib != null &&
    endpoint.max_memory_mib != null;
  const bounds = {
    min_cpu_milli: minCPU,
    max_cpu_milli: maxCPU,
    min_memory_mib: minMem,
    max_memory_mib: maxMem,
  };
  const canSaveSizing =
    sizing?.kind === 'managed'
      ? hasBounds &&
        validSizing(bounds, sizing.bounds, sizing.memory_slot_mib, sizing.memory_targets_mib, true)
      : sizing?.kind === 'legacy' && minCPU <= maxCPU && minMem <= maxMem;
  async function save() {
    if (!endpoint || !canSaveSizing) return;
    setBusy(true);
    try {
      const result = await api<{ operation: Operation }>(endpointPath(projectId, endpoint.id), {
        method: 'PATCH',
        headers: { 'Idempotency-Key': newRequestKey(), 'If-Match': `"${endpoint.version}"` },
        body: JSON.stringify({
          autoscaling: {
            min_cpu_milli: minCPU,
            max_cpu_milli: maxCPU,
            min_memory_mib: minMem,
            max_memory_mib: maxMem,
          },
        }),
      });
      for (let i = 0; i < 25; i++) {
        await new Promise((resolve) => setTimeout(resolve, 1000));
        const op = await api<Operation>(
          `${projectPath(projectId)}/operations/${result.operation.id}`,
        );
        if (op.state === 'succeeded') {
          await onChanged();
          return;
        }
        if (op.state === 'failed') throw new Error(`${op.error_code}: ${op.error_message}`);
      }
      throw new Error('操作仍在执行，请查看操作记录');
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  }
  async function saveLifecycle() {
    if (!endpoint || endpoint.state !== 'active') return;
    setBusy(true);
    try {
      await api(endpointPath(projectId, endpoint.id) + '/lifecycle', {
        method: 'PATCH',
        headers: { 'If-Match': `"${endpoint.version}"` },
        body: JSON.stringify({ scale_to_zero: scaleToZero, idle_timeout_seconds: idleTimeout }),
      });
      await onChanged();
    } catch (e) {
      showError(e);
    } finally {
      setBusy(false);
    }
  }
  async function changeLifecycle() {
    if (!endpoint || !lifecycleAction || busy || readOnly || lifecycleController.current) return;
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
        throw new Error(final.error_message || `${message}，请查看操作记录。`);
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
          <select value={endpoint?.id || ''} onChange={(e) => setSelected(e.target.value)}>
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
                <h2>自动伸缩边界</h2>
                {status(endpoint.observed_state)}
              </div>
              {sizing?.kind === 'managed' && !hasBounds ? (
                <p className="muted" role="status">
                  缺少已保存的规格，请刷新后再调整。
                </p>
              ) : sizing?.kind === 'managed' ? (
                <SizingFields
                  key={sizingVersion}
                  value={bounds}
                  limits={sizing.bounds}
                  memoryStep={sizing.memory_slot_mib}
                  memoryTargets={sizing.memory_targets_mib}
                  cpuLocked
                  disabled={busy || readOnly}
                  onChange={(next) => {
                    setMinCPU(next.min_cpu_milli);
                    setMaxCPU(next.max_cpu_milli);
                    setMinMem(next.min_memory_mib);
                    setMaxMem(next.max_memory_mib);
                  }}
                />
              ) : sizing?.kind === 'legacy' ? (
                <>
                  <p className="muted">
                    agent 与 scheduler 决定实际 CPU/RAM；控制面修改允许范围。250/500/750m
                    的内存须分别匹配 1/2/3Gi。逻辑 CPU 与 QEMU overcommit 硬配额不同；旧 VM
                    创建时的下限不可原地降低。
                  </p>
                  <div className="form-grid">
                    <label>
                      最小 CPU
                      <select
                        aria-label="最小 CPU"
                        value={minCPU}
                        onChange={(e) => setMinCPU(Number(e.target.value))}
                      >
                        <option value={250}>250m · 0.25 vCPU</option>
                        <option value={500}>500m · 0.5 vCPU</option>
                        <option value={750}>750m · 0.75 vCPU</option>
                        <option value={1000}>1000m · 1 vCPU</option>
                        <option value={2000}>2000m · 2 vCPU</option>
                      </select>
                    </label>
                    <label>
                      最大 CPU
                      <select
                        aria-label="最大 CPU"
                        value={maxCPU}
                        onChange={(e) => setMaxCPU(Number(e.target.value))}
                      >
                        <option value={250}>250m · 0.25 vCPU</option>
                        <option value={500}>500m · 0.5 vCPU</option>
                        <option value={750}>750m · 0.75 vCPU</option>
                        <option value={1000}>1000m · 1 vCPU</option>
                        <option value={2000}>2000m · 2 vCPU</option>
                      </select>
                    </label>
                    <label>
                      最小内存
                      <select
                        aria-label="最小内存"
                        value={minMem}
                        onChange={(e) => setMinMem(Number(e.target.value))}
                      >
                        {[1024, 2048, 3072].map((v) => (
                          <option key={v} value={v}>
                            {v} MiB
                          </option>
                        ))}
                      </select>
                    </label>
                    <label>
                      最大内存
                      <select
                        aria-label="最大内存"
                        value={maxMem}
                        onChange={(e) => setMaxMem(Number(e.target.value))}
                      >
                        {[1024, 2048, 3072].map((v) => (
                          <option key={v} value={v}>
                            {v} MiB
                          </option>
                        ))}
                      </select>
                    </label>
                  </div>
                </>
              ) : (
                <p className="muted" role="status">
                  {sizingError || (sizing ? '此实例未提供在线规格调整。' : '正在读取实例规格…')}
                </p>
              )}
              {(sizing?.kind === 'legacy' || (sizing?.kind === 'managed' && hasBounds)) && (
                <p className="sizing-impact" id="sizing-impact">
                  手动调整规格可能导致实例重启并中断现有连接。请先保存工作，必要时重新连接。
                </p>
              )}
              <button
                className="button primary"
                aria-describedby={canSaveSizing ? 'sizing-impact' : undefined}
                disabled={readOnly || busy || endpoint.workload_kind !== 'neonvm' || !canSaveSizing}
                onClick={save}
              >
                {busy ? '正在调谐…' : '保存伸缩范围'}
              </button>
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
              <div className="lifecycle-panel">
                <label className="create-check">
                  <input
                    type="checkbox"
                    checked={scaleToZero}
                    onChange={(e) => setScaleToZero(e.target.checked)}
                  />
                  空闲自动缩到 0（实验室控制器）
                </label>
                <label>
                  空闲秒数
                  <input
                    type="number"
                    min={60}
                    max={3600}
                    step={30}
                    value={idleTimeout}
                    onChange={(e) => setIdleTimeout(Number(e.target.value))}
                  />
                </label>
                <p>按真实会话与监控采样判定空闲；连接栅栏和多副本 HA 尚未完成生产验收。</p>
                <button
                  className="button"
                  disabled={
                    readOnly ||
                    busy ||
                    endpoint.state !== 'active' ||
                    idleTimeout < 60 ||
                    idleTimeout > 3600
                  }
                  onClick={saveLifecycle}
                >
                  保存生命周期策略
                </button>
                {lifecycleAction && (
                  <button className="button" disabled={readOnly || busy} onClick={changeLifecycle}>
                    {pendingLifecycle
                      ? pendingLifecycle.operationId
                        ? '继续查询原操作'
                        : '确认原请求'
                      : lifecycleAction === 'suspend'
                        ? '现在缩到 0'
                        : '唤醒 Compute'}
                  </button>
                )}
                {lifecycleAction === 'resume' && <p>唤醒后沿用此 Endpoint 的连接地址。</p>}
                {pendingLifecycle?.operationId && (
                  <p aria-live="polite">
                    <code>{pendingLifecycle.operationId}</code>{' '}
                    {observedLifecycle ? status(observedLifecycle.state) : '已受理'}
                  </p>
                )}
              </div>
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
