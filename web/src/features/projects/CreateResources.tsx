import { placementNotice } from '../../shared/placementNotice';
import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { api, ApiError, projectPath } from '../../api';
import type {
  Branch,
  BranchComputeMode,
  Operation,
  Capabilities,
  IdlePolicy,
  PostgresRuntime,
} from '../../api';
import { newRequestKey } from '../../shared/requestKey';
import { followOperation } from '../../shared/followOperation';
import { IdleFields, IdleImpact } from '../compute/IdleFields';
import {
  canEditIdle,
  idleDefault,
  idleLimits,
  idleReason,
  idleRequest,
  idleSummary,
} from '../compute/idlePolicy';
import { vmChoiceKey, vmChoices } from '../compute/vmSizing';
import { SizingFields } from '../compute/SizingFields';
import {
  availabilityLabel,
  birthChoices,
  canCreateRuntime,
  computeChoiceLabel,
  computeInputHints,
  computeRequest,
  matchingComputeChoices,
  resourceRange,
  sizingSummary,
  defaultBirthBounds,
  publishedComputeChoices,
  usesPublishedBounds,
  validBirthSizing,
  isFixedSize,
} from '../compute/sizing';
import type { Bounds } from '../compute/sizing';
import {
  canCreateEndpoint,
  creationIdleIssue,
  endpointComputeFields,
  validLegacyBounds,
} from './endpointDefaults';
import type { EndpointProject } from './endpointDefaults';
import { useEndpointDefaults } from './useEndpointDefaults';
import { branchComputeFields } from './branchComputeFields';
import {
  creationReview,
  projectCatalogFields,
  projectCatalogRefresh,
  replayScope,
} from './projectCatalog';

type Kind = 'project' | 'branch' | 'endpoint';
// Some legacy inline branch requests have no catalog entry. An empty
// field is deliberately invalid until the user has entered a number.
function emptyBounds(): Bounds {
  return {
    min_cpu_milli: NaN,
    max_cpu_milli: NaN,
    min_memory_mib: NaN,
    max_memory_mib: NaN,
  };
}

const runtimeIdentity = (value: PostgresRuntime) =>
  `${value.postgres_version}:${value.region_id}${value.flavor_id ? `:${value.flavor_id}` : ''}`;

function defaultRuntime(choices: PostgresRuntime[]) {
  return (
    choices.find((value) => canCreateRuntime(value) && value.default_flavor) ||
    choices.find(canCreateRuntime)
  );
}

export function CreateResource({
  kind,
  organizationId,
  projectId,
  branches = [],
  branchId,
  writerExists = false,
  endpointRuntimes = [],
  endpointProject,
  allowHistorical = false,
  restoreOnly = false,
  branchComputeMode,
  onDone,
  onClose,
}: {
  kind: Kind;
  organizationId?: string;
  projectId?: string;
  branches?: Branch[];
  branchId?: string;
  writerExists?: boolean;
  endpointRuntimes?: PostgresRuntime[];
  endpointProject?: EndpointProject;
  allowHistorical?: boolean;
  restoreOnly?: boolean;
  branchComputeMode?: BranchComputeMode;
  onDone: (resourceId: string) => void;
  onClose: () => void;
}) {
  const [name, setName] = useState('');
  const [defaultBranch, setDefaultBranch] = useState('main');
  const [parent, setParent] = useState(
    branchId || branches.find((b) => b.is_default)?.id || branches[0]?.id || '',
  );
  const [pointKind, setPointKind] = useState<'current' | 'timestamp' | 'lsn'>(
    restoreOnly ? 'timestamp' : 'current',
  );
  const [point, setPoint] = useState('');
  const [pointPreview, setPointPreview] = useState<{
    branch_id: string;
    source_timeline_id: string;
    lsn: string;
    retention_pinned: false;
    input: string;
    kind: string;
  } | null>(null);
  const [previewBusy, setPreviewBusy] = useState(false);
  const [previewError, setPreviewError] = useState('');
  const previewEpoch = useRef(0);
  useEffect(() => {
    previewEpoch.current++;
    setPointPreview(null);
    setPreviewError('');
    setPreviewBusy(false);
  }, [parent, pointKind, point]);
  const selectedPreview =
    pointPreview?.branch_id === parent &&
    pointPreview.input === point &&
    pointPreview.kind === pointKind
      ? pointPreview
      : null;
  async function previewPoint() {
    const epoch = ++previewEpoch.current;
    setPreviewBusy(true);
    setPreviewError('');
    try {
      const query = new URLSearchParams({ [pointKind]: point });
      const value = await api<{
        branch_id: string;
        source_timeline_id: string;
        lsn: string;
        retention_pinned: false;
      }>(
        projectPath(projectId || '') +
          '/branches/' +
          encodeURIComponent(parent) +
          '/restore-point?' +
          query.toString(),
      );
      if (epoch === previewEpoch.current) {
        if (value.branch_id !== parent || value.retention_pinned !== false)
          throw new Error('恢复来源观察不匹配');
        setPointPreview({ ...value, input: point, kind: pointKind });
      }
    } catch (reason) {
      if (epoch === previewEpoch.current) {
        setPointPreview(null);
        setPreviewError(reason instanceof Error ? reason.message : String(reason));
      }
    } finally {
      if (epoch === previewEpoch.current) setPreviewBusy(false);
    }
  }
  const [window, setWindow] = useState<{ min_readable_lsn: string; latest_lsn: string } | null>(
    null,
  );
  const [windowError, setWindowError] = useState('');
  const [functionPolicy, setFunctionPolicy] = useState<'inherit_paused' | 'omit'>('inherit_paused');
  const [functionConsent, setFunctionConsent] = useState(false);
  const [historicalFunctionConsent, setHistoricalFunctionConsent] = useState(false);
  const [parentFunctions, setParentFunctions] = useState<{
    enabled: boolean;
    count: number;
  } | null>(null);
  const [functionPolicyError, setFunctionPolicyError] = useState('');
  useEffect(() => {
    setParentFunctions(null);
    setFunctionPolicyError('');
    setFunctionConsent(false);
    setHistoricalFunctionConsent(false);
    if (kind !== 'branch' || !parent || !projectId) return;
    const controller = new AbortController();
    void api<{ branch_copy_enabled: boolean; items: { state: string }[] }>(
      `${projectPath(projectId)}/branches/${encodeURIComponent(parent)}/functions?limit=100`,
      { signal: controller.signal },
    )
      .then((value) => {
        if (!controller.signal.aborted)
          setParentFunctions({
            enabled: value.branch_copy_enabled === true,
            count: value.items.filter((f) => !['deleting', 'deleted'].includes(f.state)).length,
          });
      })
      .catch((reason) => {
        if (!controller.signal.aborted)
          setFunctionPolicyError(reason instanceof Error ? reason.message : String(reason));
      });
    return () => controller.abort();
  }, [kind, parent, projectId]);
  useEffect(() => {
    setWindow(null);
    setWindowError('');
    if (kind !== 'branch' || pointKind === 'current' || !parent) return;
    const controller = new AbortController();
    void api<{ min_readable_lsn: string; latest_lsn: string }>(
      `${projectPath(projectId || '')}/branches/${encodeURIComponent(parent)}/restore-window`,
      { signal: controller.signal },
    )
      .then((value) => {
        if (!controller.signal.aborted) setWindow(value);
      })
      .catch((reason) => {
        if (!controller.signal.aborted)
          setWindowError(reason instanceof Error ? reason.message : String(reason));
      });
    return () => controller.abort();
  }, [kind, parent, pointKind, projectId]);
  const [includeWriter, setIncludeWriter] = useState(true);
  const canIncludeWriter = branchComputeMode === 'inline_optional';
  const branchUnavailable = kind === 'branch' && branchComputeMode === 'unavailable';
  const [endpointType, setEndpointType] = useState<'read_write' | 'read_only'>(
    writerExists ? 'read_only' : 'read_write',
  );
  const [password, setPassword] = useState('');
  const defaults = useEndpointDefaults(
    kind === 'endpoint' ? endpointProject : undefined,
    projectId,
  );
  const [override, setOverride] = useState(false);
  const [overrideIdle, setOverrideIdle] = useState(false);
  const [idleDraft, setIdleDraft] = useState<IdlePolicy>();
  const [forbidden, setForbidden] = useState(false);
  const accessDenied =
    forbidden || (kind === 'endpoint' && !canCreateEndpoint(endpointProject, projectId));
  const [pendingScope, setPendingScope] = useState<string>();
  const awaitingReceipt = pendingScope !== undefined;
  useEffect(() => {
    if (!awaitingReceipt) return;
    function warn(event: BeforeUnloadEvent) {
      event.preventDefault();
      event.returnValue = true;
    }
    globalThis.addEventListener('beforeunload', warn);
    return () => globalThis.removeEventListener('beforeunload', warn);
  }, [awaitingReceipt]);
  const inheriting = defaults.enabled && !override;
  const endpointRuntime = defaults.enabled ? undefined : defaultRuntime(endpointRuntimes);
  const drafts = useRef(new Map<string, Bounds>());
  const [bounds, setBounds] = useState<Bounds>(() =>
    endpointRuntime ? defaultBirthBounds(endpointRuntime) : emptyBounds(),
  );
  const [published, setRuntimes] = useState<PostgresRuntime[]>(endpointRuntimes);
  const runtimes = defaults.enabled ? (defaults.preview?.choices ?? []) : published;
  const [runtimeKey, setRuntimeKey] = useState(
    endpointRuntime ? runtimeIdentity(endpointRuntime) : '',
  );
  const [runtimeError, setRuntimeError] = useState('');
  const [rejectedRuntime, setRejectedRuntime] = useState<PostgresRuntime>();
  const [catalogReview, setCatalogReview] = useState<'refresh' | 'confirm' | 'confirmed'>();
  const [refreshNotice, setRefreshNotice] = useState('');
  const [runtimeRevision, setRuntimeRevision] = useState(0);
  const selectRuntime = kind === 'project' || (kind === 'endpoint' && !inheriting);
  const selectedRuntime = runtimes.find(
    (value) => runtimeIdentity(value) === runtimeKey && canCreateRuntime(value),
  );
  useEffect(() => {
    if (kind !== 'project') return;
    const controller = new AbortController();
    api<Capabilities>('/api/v1/capabilities', { signal: controller.signal })
      .then((capabilities) => {
        if (controller.signal.aborted) return;
        const choices = publishedComputeChoices(capabilities);
        setRuntimes(choices);
        const first = defaultRuntime(choices);
        if (first) {
          const key = runtimeIdentity(first);
          setRuntimeKey(key);
          setBounds(defaultBirthBounds(first, drafts.current.get(key)));
        } else setRuntimeError('当前没有可创建的 PostgreSQL 版本，请稍后重试。');
      })
      .catch(() => {
        if (!controller.signal.aborted) setRuntimeError('无法获取可用版本，请重新打开创建窗口。');
      });
    return () => controller.abort();
  }, [kind]);
  const presets = selectedRuntime?.memory_scaling === 'vm' ? vmChoices(selectedRuntime) : undefined;
  const managedRuntime =
    selectedRuntime && usesPublishedBounds(selectedRuntime) ? selectedRuntime : undefined;
  const chosen = inheriting ? defaults.preview?.runtime : selectedRuntime;
  const idleCap = inheriting
    ? defaults.preview?.value.lifecycle_capability
    : chosen?.lifecycle_capability;
  const idleBase = defaults.enabled ? defaults.preview?.value.lifecycle : idleDefault(idleCap);
  const requestedIdle = overrideIdle ? idleDraft : null;
  const idleWarning =
    defaults.preview && chosen && requestedIdle !== undefined
      ? creationIdleIssue(defaults.preview.value, chosen, requestedIdle, inheriting)
      : '';
  const endpointFields =
    defaults.ready && defaults.preview && endpointProject && requestedIdle !== undefined
      ? endpointComputeFields(
          endpointProject,
          defaults.preview.value,
          chosen,
          inheriting ? null : bounds,
          requestedIdle,
        )
      : undefined;
  const branchCompute = branchComputeFields(
    branchComputeMode,
    includeWriter,
    password,
    computeRequest(bounds),
  );
  const withEndpoint = branchCompute.create_endpoint;
  const targetValid =
    kind === 'project' ? !!organizationId : !!projectId && (kind !== 'endpoint' || !!branchId);
  const projectGuard =
    kind === 'project' && selectedRuntime
      ? projectCatalogFields(selectedRuntime, runtimes)
      : undefined;
  const selection = creationReview(
    kind,
    projectGuard,
    defaults.enabled ? endpointFields : undefined,
  );
  const missingGuard = kind === 'project' && !!selectedRuntime && !projectGuard;
  const refreshRuntime = rejectedRuntime ?? (missingGuard ? selectedRuntime : undefined);
  const sizingValid =
    targetValid &&
    !accessDenied &&
    !missingGuard &&
    (!catalogReview || catalogReview === 'confirmed') &&
    (defaults.enabled
      ? !!endpointFields
      : kind === 'branch'
        ? !withEndpoint ||
          ((!runtimes.length || !!selectedRuntime) && validLegacyBounds(bounds, selectedRuntime))
        : !!selectedRuntime &&
          (managedRuntime
            ? validBirthSizing(bounds, managedRuntime)
            : validLegacyBounds(bounds, selectedRuntime)));
  // On refresh a withdrawn flavor has no selectedRuntime. Retain the exact
  // draft and offer equivalent choices before asking the user to start over.
  const matchingSource = managedRuntime ?? (!selectedRuntime ? rejectedRuntime : undefined);
  const matching =
    selectRuntime &&
    (!defaults.enabled || defaults.ready) &&
    matchingSource &&
    usesPublishedBounds(matchingSource) &&
    (!selectedRuntime || !validBirthSizing(bounds, matchingSource))
      ? matchingComputeChoices(runtimes, matchingSource, bounds)
      : [];

  const [busy, setBusy] = useState(false);
  const [operation, setOperation] = useState<Operation | null>(null);
  const [resourceId, setResourceId] = useState('');
  const [operationProject, setOperationProject] = useState('');
  const [error, setError] = useState('');
  const [trackingNotice, setTrackingNotice] = useState('');
  const polling = useRef<AbortController | null>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      polling.current?.abort();
    };
  }, []);
  const requestKey = useRef<string>('');
  const titles = {
    project: '创建项目',
    branch: restoreOnly ? '恢复到新分支' : '创建数据库分支',
    endpoint: '创建 Compute Endpoint',
  };
  const resetKey = () => {
    requestKey.current = '';
  };
  const fieldsLocked = busy || !!operation || accessDenied || awaitingReceipt;
  const sizingDisabled =
    fieldsLocked || catalogReview === 'refresh' || (defaults.enabled && !defaults.ready);
  function changeBounds(next: Bounds) {
    if (runtimeKey) drafts.current.set(runtimeKey, next);
    setBounds(next);
    if (catalogReview === 'confirmed') setCatalogReview('confirm');
    resetKey();
  }

  function toggleInheritance() {
    if (sizingDisabled || !defaults.preview) return;
    // First override starts with the exact preview. Subsequent toggles keep
    // the user's custom draft separate from any newly loaded project values.
    if (inheriting && !runtimeKey && defaults.preview.runtime) {
      const key = runtimeIdentity(defaults.preview.runtime);
      const initial = computeRequest(defaults.preview.value.autoscaling);
      drafts.current.set(key, initial);
      setRuntimeKey(key);
      setBounds(initial);
    }
    setOverride(!override);
    setError('');
    resetKey();
  }

  function toggleIdle() {
    if (sizingDisabled || !defaults.enabled) return;
    if (!overrideIdle) {
      if (!idleBase || !canEditIdle(idleCap)) return;
      setIdleDraft(idleDraft ?? idleRequest(idleBase));
    }
    setOverrideIdle(!overrideIdle);
    setError('');
    resetKey();
  }

  async function refreshSizing() {
    if (busy || operation || awaitingReceipt || !refreshRuntime) return;
    setBusy(true);
    setRefreshNotice('正在获取可用规格…');
    const controller = new AbortController();
    polling.current = controller;
    try {
      const capabilities = await api<Capabilities>('/api/v1/capabilities', {
        signal: controller.signal,
      });
      if (!mounted.current || controller.signal.aborted) return;
      const choices = publishedComputeChoices(
        capabilities,
        kind === 'endpoint' ? refreshRuntime : undefined,
      );
      if (kind === 'project') {
        const review = projectCatalogRefresh(
          refreshRuntime,
          choices,
          !!catalogReview && catalogReview !== 'confirmed',
        );
        if (review === 'retry') {
          setRefreshNotice('暂时无法确认新的规格目录。已保留输入，请稍后重新获取。');
          return;
        }
        if (review === 'confirm') {
          setCatalogReview('confirm');
          resetKey();
        }
      }
      const key = runtimeIdentity(refreshRuntime);
      const current = choices.find(
        (item) =>
          item.postgres_version === refreshRuntime.postgres_version &&
          item.region_id === refreshRuntime.region_id &&
          item.flavor_id === refreshRuntime.flavor_id &&
          canCreateRuntime(item),
      );
      setRuntimes(choices);
      setError('');
      if (!current) {
        setRejectedRuntime(refreshRuntime);
        setRuntimeKey('');
        setRefreshNotice('原规格当前不可用，请选择其他可用规格或稍后重新获取。');
        return;
      }
      const valid = usesPublishedBounds(current)
        ? validBirthSizing(bounds, current)
        : validLegacyBounds(bounds, current);
      setRuntimeKey(key);
      if (!valid) resetKey();
      setRuntimeRevision((n) => n + 1);
      setRejectedRuntime(undefined);
      setRefreshNotice(
        valid
          ? '已更新可用规格，保留了当前选择。请确认后再提交。'
          : '当前规格已变化，已保留你的填写内容。请调整资源或选择合适的规格后再提交。',
      );
    } catch {
      if (mounted.current) setRefreshNotice('获取规格失败，已保留当前填写内容，请稍后再试。');
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  async function follow(project: string, id: string, resource: string) {
    polling.current?.abort();
    const controller = new AbortController();
    polling.current = controller;
    const current = await followOperation({
      id,
      signal: controller.signal,
      read: (signal) => api<Operation>(`${projectPath(project)}/operations/${id}`, { signal }),
      onValue: (value) => {
        setOperation(value);
        setTrackingNotice('');
      },
      onUnavailable: () => setTrackingNotice('服务暂时不可用，正在继续查询已受理的操作。'),
    });
    if (!current) {
      setError('状态查询暂未完成，可继续查询或在操作记录中跟踪。');
      return;
    }
    if (current.state === 'succeeded') {
      onDone(resource);
      return;
    }
    setError(
      current.state === 'cancelled'
        ? '操作已取消，可在操作记录中查看。'
        : placementNotice(current) ||
            current.error_message ||
            '操作未完成，请在操作记录中查看详情。',
    );
  }

  async function submit(event: FormEvent) {
    event.preventDefault();
    if (
      busy ||
      operation ||
      !sizingValid ||
      branchUnavailable ||
      (selectRuntime && !selectedRuntime)
    )
      return;
    if (
      kind === 'branch' &&
      (!parentFunctions ||
        functionPolicyError ||
        (parentFunctions.enabled &&
          parentFunctions.count > 0 &&
          functionPolicy === 'inherit_paused' &&
          (!functionConsent || (pointKind !== 'current' && !historicalFunctionConsent))))
    )
      return;
    setBusy(true);
    setError('');
    setRejectedRuntime(undefined);
    setRefreshNotice('');
    let received = false;
    const path =
      kind === 'project'
        ? `/api/v1/organizations/${encodeURIComponent(organizationId!)}/projects`
        : kind === 'branch'
          ? `${projectPath(projectId || '')}/branches`
          : `${projectPath(projectId || '')}/endpoints`;
    const body =
      kind === 'project'
        ? {
            name,
            default_branch_name: defaultBranch,
            region_id: selectedRuntime!.region_id,
            postgres_version: selectedRuntime!.postgres_version,
            ...(selectedRuntime!.flavor_id ? { flavor_id: selectedRuntime!.flavor_id } : {}),
            ...selection,
            password,
            autoscaling: computeRequest(bounds),
          }
        : kind === 'branch'
          ? {
              name,
              parent_branch_id: parent,
              ...branchCompute,
              ...(parentFunctions?.enabled
                ? {
                    function_copy_policy: functionPolicy,
                    acknowledge_function_environment_copy: functionConsent,
                    acknowledge_current_functions_for_historical_data: historicalFunctionConsent,
                  }
                : {}),
              ...(selectedPreview
                ? {
                    parent_lsn: selectedPreview.lsn,
                    expected_parent_timeline_id: selectedPreview.source_timeline_id,
                  }
                : pointKind === 'timestamp'
                  ? { parent_timestamp: point }
                  : pointKind === 'lsn'
                    ? { parent_lsn: point }
                    : {}),
            }
          : {
              branch_id: branchId,
              type: endpointType,
              ...(endpointType === 'read_write' ? { password } : {}),
              ...(defaults.enabled
                ? selection
                : {
                    ...(selectedRuntime?.flavor_id ? { flavor_id: selectedRuntime.flavor_id } : {}),
                    autoscaling: computeRequest(bounds),
                  }),
            };
    const scope = replayScope(path, selection);
    try {
      if (awaitingReceipt && (!requestKey.current || scope !== pendingScope)) {
        setError('当前项目或目录已变化，无法按原参数重试。请查看操作记录。');
        return;
      }
      if (!requestKey.current) requestKey.current = newRequestKey();
      const accepted = await api<{
        resource: { id: string; project_id?: string };
        operation: Operation;
      }>(path, {
        method: 'POST',
        headers: {
          'Idempotency-Key': requestKey.current,
          ...(kind === 'project' || kind === 'endpoint'
            ? { 'X-Neon-Compute-Sizing': 'cpu-step-milli' }
            : {}),
        },
        body: JSON.stringify(body),
      });
      if (!accepted?.resource?.id || !accepted.operation?.id)
        throw new Error('未收到完整的创建回执。请先查看操作记录。');
      received = true;
      setPendingScope(undefined);
      setPassword('');
      setResourceId(accepted.resource.id);
      setOperationProject(accepted.resource.project_id || accepted.resource.id);
      setOperation(accepted.operation);
      await follow(
        accepted.resource.project_id || accepted.resource.id,
        accepted.operation.id,
        accepted.resource.id,
      );
    } catch (reason) {
      if (!mounted.current) return;
      const guarded = kind === 'project' && selection?.catalog_version;
      if (
        !received &&
        !!requestKey.current &&
        kind !== 'branch' &&
        (!(reason instanceof ApiError) || reason.status >= 500 || reason.status === 408)
      ) {
        setPendingScope(scope);
      } else if (
        !received &&
        guarded &&
        reason instanceof ApiError &&
        reason.status === 409 &&
        reason.code === 'compute_defaults_changed'
      ) {
        setPendingScope(undefined);
        setCatalogReview('refresh');
        setRejectedRuntime(selectedRuntime);
        setError('规格目录已更新。已保留输入，请重新获取可用规格并确认。');
        return;
      } else if (!received && defaults.enabled && reason instanceof ApiError) {
        if (reason.status === 403 || reason.status === 401) {
          setForbidden(true);
        } else if (!awaitingReceipt && [409, 412, 422].includes(reason.status)) {
          defaults.invalidate();
        }
      } else if (
        !received &&
        !awaitingReceipt &&
        selectRuntime &&
        reason instanceof ApiError &&
        reason.status === 422 &&
        (reason.code === 'invalid_dsga_bounds' || reason.code === 'postgres_runtime_unavailable')
      )
        setRejectedRuntime(selectedRuntime);
      setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  function requestClose() {
    if (busy) return;
    if (
      awaitingReceipt &&
      !globalThis.confirm(
        '尚未确认创建结果。关闭后会丢失本次请求编号和输入。请先查看操作记录，避免重复创建。确认关闭？',
      )
    )
      return;
    onClose();
  }

  async function retry() {
    if (!operationProject || !operation) return;
    setBusy(true);
    setError('');
    try {
      await api(`${projectPath(operationProject)}/operations/${operation.id}/retry`, {
        method: 'POST',
      });
      await follow(operationProject, operation.id, resourceId);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      setBusy(false);
    }
  }

  async function continueTracking() {
    if (!operation || !operationProject || busy) return;
    setBusy(true);
    setError('');
    try {
      await follow(operationProject, operation.id, resourceId);
    } catch (reason) {
      if (mounted.current) setError(reason instanceof Error ? reason.message : String(reason));
    } finally {
      if (mounted.current) setBusy(false);
    }
  }

  return (
    <div
      className="modal-backdrop"
      role="presentation"
      onMouseDown={(event) => {
        if (event.target === event.currentTarget && !awaitingReceipt) requestClose();
      }}
    >
      <section
        className="modal create-modal"
        role="dialog"
        aria-modal="true"
        aria-label={titles[kind]}
      >
        <div className="create-modal-header">
          <div>
            <small>NEON / PROVISIONING</small>
            <h2>{titles[kind]}</h2>
          </div>
          <button
            className="icon-button"
            type="button"
            onClick={requestClose}
            disabled={busy}
            aria-label="关闭创建窗口"
          >
            ×
          </button>
        </div>
        <p className="muted">
          {branchUnavailable
            ? '此项目当前无法创建分支。'
            : kind === 'branch' && !withEndpoint
              ? '请求会生成持久 Operation，创建独立 Timeline。稍后可为此分支单独创建 Compute Endpoint。'
              : '请求会生成持久 Operation，依次调谐 Storage Controller、NeonVM 和 Proxy，并在 SQL 探针成功后标记就绪。'}
        </p>
        <form onSubmit={submit}>
          {accessDenied && (
            <p role="alert">
              当前项目或账号无法创建计算实例。已保留输入，请核对项目状态和权限后重新打开。
            </p>
          )}
          {awaitingReceipt && !operation && (
            <p role="alert">尚未确认创建结果。请先查看操作记录。再次提交会沿用原请求编号和参数。</p>
          )}
          {defaults.enabled && (
            <div className="sizing-review">
              <strong>{inheriting ? '使用项目默认值' : '仅本次自定义'}</strong>
              {defaults.error ? (
                <p role="alert">{defaults.error} 当前输入已保留，暂时无法提交。</p>
              ) : !defaults.ready ? (
                <p role="status">正在读取项目默认值和可用规格…</p>
              ) : defaults.preview?.runtime ? (
                <p role="status">
                  {defaults.preview.value.inherited ? '项目沿用平台默认值' : '项目默认值'}
                  {' · '}
                  {defaults.preview.value.flavor_id || '单一规格'}
                  {' · '}
                  {sizingSummary(defaults.preview.value.autoscaling)}
                </p>
              ) : (
                <p role="alert">
                  项目默认规格已失效。请为本次创建选择可用规格，或更新项目默认值后重新读取。
                </p>
              )}
              <p className="subtle-note">
                仅设置本次新建实例的 CPU 和内存。现有实例和项目默认值保持不变。
              </p>
              <button
                type="button"
                className="button"
                disabled={sizingDisabled || (!inheriting && !defaults.preview?.runtime)}
                onClick={toggleInheritance}
              >
                {inheriting ? '仅本次自定义' : '恢复项目默认值'}
              </button>
              <button
                type="button"
                className="button"
                disabled={fieldsLocked || defaults.pending}
                onClick={() => {
                  resetKey();
                  setError('');
                  defaults.reload();
                }}
              >
                重新读取默认值和规格
              </button>
              {override && defaults.ready && runtimeKey && !selectedRuntime && (
                <p role="alert">
                  原规格已不可用。已保留输入，请选择其他规格。
                  {validLegacyBounds(bounds) && sizingSummary(bounds)}
                </p>
              )}
            </div>
          )}
          {selectRuntime && (
            <label className="create-field">
              {kind === 'project' ? 'PostgreSQL 版本与地域' : 'Compute 规格'}
              <select
                aria-label={kind === 'project' ? 'PostgreSQL 版本与地域' : 'Compute 规格'}
                value={selectedRuntime ? runtimeKey : ''}
                disabled={sizingDisabled}
                onChange={(event) => {
                  const value = runtimes.find(
                    (item) => runtimeIdentity(item) === event.target.value,
                  );
                  if (!value || !canCreateRuntime(value)) return;
                  const key = runtimeIdentity(value);
                  setRuntimeKey(key);
                  if (catalogReview === 'confirmed') setCatalogReview('confirm');
                  if (rejectedRuntime) setError('');
                  setRejectedRuntime(undefined);
                  setRefreshNotice('');
                  setBounds(
                    drafts.current.get(key) ??
                      (catalogReview
                        ? bounds
                        : defaults.preview?.runtime === value
                          ? computeRequest(defaults.preview.value.autoscaling)
                          : defaultBirthBounds(value)),
                  );
                  resetKey();
                }}
              >
                {!selectedRuntime && (
                  <option value="">
                    {kind === 'endpoint' && !runtimes.length
                      ? '此项目当前没有可创建的规格'
                      : '请选择可用规格'}
                  </option>
                )}
                {runtimes.map((value) => (
                  <option
                    key={runtimeIdentity(value)}
                    value={runtimeIdentity(value)}
                    disabled={!canCreateRuntime(value)}
                  >
                    {computeChoiceLabel(value)}
                    {availabilityLabel(value)}
                  </option>
                ))}
              </select>
              {runtimeError && <span role="alert">{runtimeError}</span>}
              {missingGuard && (
                <span role="alert">暂时无法核对规格目录版本。已保留输入，请重新获取可用规格。</span>
              )}
            </label>
          )}
          {kind !== 'endpoint' && (
            <label className="create-field">
              {kind === 'project' ? '项目名称' : '分支名称'}
              <input
                required
                maxLength={kind === 'project' ? 64 : 63}
                disabled={kind === 'project' && fieldsLocked}
                value={name}
                onChange={(e) => {
                  setName(e.target.value);
                  resetKey();
                }}
                placeholder={kind === 'project' ? '例如 AI Workspace' : '例如 preview-feature'}
              />
            </label>
          )}
          {kind === 'project' && (
            <label className="create-field">
              默认分支
              <input
                required
                maxLength={63}
                disabled={fieldsLocked}
                value={defaultBranch}
                onChange={(e) => {
                  setDefaultBranch(e.target.value);
                  resetKey();
                }}
              />
            </label>
          )}
          {kind === 'branch' && (
            <>
              <label className="create-field">
                父分支
                <select
                  aria-label="父分支"
                  value={parent}
                  onChange={(e) => {
                    setParent(e.target.value);
                    resetKey();
                  }}
                >
                  {branches
                    .filter((b) => b.state === 'ready' && !b.expires_at)
                    .map((b) => (
                      <option key={b.id} value={b.id}>
                        {b.name} · {b.id}
                      </option>
                    ))}
                </select>
              </label>
              {(allowHistorical || restoreOnly) && (
                <>
                  <label className="create-field">
                    分支起点
                    <select
                      aria-label="分支起点"
                      value={pointKind}
                      onChange={(e) => {
                        setPointKind(e.target.value as typeof pointKind);
                        setPoint('');
                        resetKey();
                      }}
                    >
                      {!restoreOnly && <option value="current">当前状态</option>}
                      <option value="timestamp">历史时间（UTC）</option>
                      <option value="lsn">指定 LSN</option>
                    </select>
                  </label>
                  {pointKind !== 'current' && (
                    <>
                      <label className="create-field">
                        {pointKind === 'timestamp' ? '恢复时间（RFC3339，含时区）' : '恢复 LSN'}
                        <input
                          aria-label={pointKind === 'timestamp' ? '恢复时间' : '恢复 LSN'}
                          value={point}
                          required
                          maxLength={64}
                          placeholder={
                            pointKind === 'timestamp' ? '2026-10-07T06:00:00.000Z' : '0/1A2B3C8'
                          }
                          onChange={(e) => {
                            setPoint(e.target.value);
                            resetKey();
                          }}
                        />
                      </label>
                      <button
                        type="button"
                        className="button"
                        disabled={busy || !!operation || previewBusy || !point || !parent}
                        onClick={() => void previewPoint()}
                      >
                        {previewBusy ? '正在预览…' : '预览时间点'}
                      </button>
                      {previewError && <p role="alert">{previewError}</p>}
                      {selectedPreview && (
                        <p role="status">
                          已解析 LSN：{selectedPreview.lsn}
                          。确认后使用该精确点；历史尚未固定，受理时重新校验原 Timeline 和保留范围。
                        </p>
                      )}
                      <div className="subtle-note" role="status">
                        {windowError ||
                          (window
                            ? `可恢复 LSN：${window.min_readable_lsn} 至 ${window.latest_lsn}。提交时重新校验；恢复会创建独立分支和连接入口。`
                            : '正在读取存储历史边界…')}
                      </div>
                    </>
                  )}
                </>
              )}
              {functionPolicyError && (
                <p role="alert">
                  无法读取父分支函数策略：{functionPolicyError}。请重新打开创建窗口后重试。
                </p>
              )}
              {!parentFunctions && !functionPolicyError && (
                <p role="status">正在读取父分支函数策略…</p>
              )}
              {parentFunctions?.enabled && (
                <>
                  <label className="create-field">
                    函数策略
                    <select
                      aria-label="函数策略"
                      value={functionPolicy}
                      onChange={(e) => {
                        setFunctionPolicy(e.target.value as typeof functionPolicy);
                        setFunctionConsent(false);
                        setHistoricalFunctionConsent(false);
                        resetKey();
                      }}
                    >
                      <option value="inherit_paused">继承父分支函数，准备后保持暂停</option>
                      <option value="omit">仅创建数据库分支，不复制函数</option>
                    </select>
                  </label>
                  {functionPolicy === 'inherit_paused' && (
                    <>
                      <p className="subtle-note">
                        固定受理时的父分支函数版本。若暂不创建 Writer，函数等待此分支的 Writer
                        准备；触发器默认停用，公开访问和日志采集需要另行授权。
                      </p>
                      {parentFunctions.count > 0 && (
                        <label className="create-check">
                          <input
                            type="checkbox"
                            aria-label="确认复制函数环境"
                            checked={functionConsent}
                            onChange={(e) => {
                              setFunctionConsent(e.target.checked);
                              resetKey();
                            }}
                          />
                          确认将父分支 {parentFunctions.count}{' '}
                          个函数的环境变量复制到独立的子分支环境。
                        </label>
                      )}
                      {parentFunctions.count > 0 && pointKind !== 'current' && (
                        <label className="create-check">
                          <input
                            type="checkbox"
                            aria-label="确认历史 SQL 使用当前函数代码"
                            checked={historicalFunctionConsent}
                            onChange={(e) => {
                              setHistoricalFunctionConsent(e.target.checked);
                              resetKey();
                            }}
                          />
                          确认历史 SQL
                          数据点使用本次受理时的函数代码与环境；这不代表历史时间点的代码版本。
                        </label>
                      )}
                    </>
                  )}
                </>
              )}
              <label className="create-check">
                <input
                  type="checkbox"
                  checked={withEndpoint}
                  disabled={!canIncludeWriter || busy || !!operation}
                  onChange={(e) => {
                    setIncludeWriter(e.target.checked);
                    resetKey();
                  }}
                />
                同时创建读写 Compute Endpoint
              </label>
            </>
          )}
          {kind === 'endpoint' && (
            <>
              <p className="create-target">
                目标分支：<code>{branchId}</code>
              </p>
              <label className="create-field">
                Compute 类型
                <select
                  aria-label="Compute 类型"
                  value={endpointType}
                  disabled={fieldsLocked}
                  onChange={(e) => {
                    setEndpointType(e.target.value as 'read_write' | 'read_only');
                    resetKey();
                  }}
                >
                  <option value="read_write" disabled={writerExists}>
                    读写主计算节点（每分支一个）
                  </option>
                  <option value="read_only">只读计算节点（可创建多个）</option>
                </select>
                <small>
                  只读节点共享分支存储，使用主计算节点的数据库角色密码，通过自己的 Endpoint Selector
                  连接。
                </small>
              </label>
            </>
          )}
          {(kind !== 'branch' || withEndpoint) &&
            (kind !== 'endpoint' || endpointType === 'read_write') && (
              <label className="create-field">
                数据库角色密码
                <input
                  type="password"
                  aria-label="数据库角色密码"
                  required
                  minLength={12}
                  maxLength={256}
                  autoComplete="new-password"
                  value={password}
                  disabled={fieldsLocked}
                  onChange={(e) => {
                    setPassword(e.target.value);
                    resetKey();
                  }}
                />
                <small>
                  {kind === 'endpoint'
                    ? '重建已有分支的读写 Compute 时，请使用原数据库角色密码。创建计算不会轮换数据库密码。'
                    : '创建后请保存。'}
                  控制数据库和 Operation 不保存明文，页面在请求受理后清空输入。
                </small>
              </label>
            )}
          {!inheriting &&
            (kind !== 'branch' || withEndpoint) &&
            (!selectRuntime || !!selectedRuntime) &&
            (managedRuntime ? (
              <>
                <SizingFields
                  key={runtimeKey + ':' + runtimeRevision}
                  value={bounds}
                  limits={managedRuntime.bounds}
                  memoryStep={managedRuntime.memory_slot_mib}
                  birth={birthChoices(managedRuntime)}
                  defaults={
                    defaults.preview?.runtime === managedRuntime
                      ? defaults.preview.value.autoscaling
                      : defaultBirthBounds(managedRuntime)
                  }
                  inputHints={computeInputHints(runtimes, managedRuntime)}
                  disabled={sizingDisabled}
                  onChange={changeBounds}
                />
              </>
            ) : (
              <div className="form-grid create-bounds">
                <p className="subtle-note">
                  上下限相同表示固定大小。按 mCPU 和 MiB 填写，最小值不能超过最大值。
                  {selectedRuntime &&
                    (presets
                      ? ' 可直接选用下方规格，或输入对应的 CPU 与内存组合。'
                      : ' 当前服务未提供规格列表，提交时将校验 CPU 与内存组合。')}
                  {kind === 'branch' &&
                    !selectedRuntime &&
                    (runtimes.length
                      ? ' 此项目暂无可创建的规格，可取消同时创建计算节点。'
                      : ' 当前没有可用的默认范围，请填写四项资源值。')}
                </p>
                {presets && (
                  <label>
                    计算规格
                    <select
                      aria-label="计算规格"
                      disabled={sizingDisabled}
                      value={
                        presets.some((item) => vmChoiceKey(item) === vmChoiceKey(bounds))
                          ? vmChoiceKey(bounds)
                          : ''
                      }
                      onChange={(event) => {
                        const option = presets.find(
                          (item) => vmChoiceKey(item) === event.target.value,
                        );
                        if (option) changeBounds(computeRequest(option));
                      }}
                    >
                      <option value="" disabled>
                        请选择完整组合或继续填写
                      </option>
                      {[true, false].map((fixed) => {
                        const entries = presets.filter((item) => isFixedSize(item) === fixed);
                        const label = fixed ? '固定规格' : '自动伸缩';
                        return (
                          entries.length > 0 && (
                            <optgroup key={label} label={label}>
                              {entries.map((item) => (
                                <option key={vmChoiceKey(item)} value={vmChoiceKey(item)}>
                                  {sizingSummary(item)}
                                </option>
                              ))}
                            </optgroup>
                          )
                        );
                      })}
                    </select>
                  </label>
                )}
                {(
                  [
                    ['min_cpu_milli', '最小 CPU'],
                    ['max_cpu_milli', '最大 CPU'],
                    ['min_memory_mib', '最小内存'],
                    ['max_memory_mib', '最大内存'],
                  ] as const
                ).map(([key, label]) => {
                  const cpu = key.endsWith('_milli');
                  return (
                    <label key={key}>
                      {label}（{cpu ? 'mCPU' : 'MiB'}）
                      <input
                        type="number"
                        required
                        aria-label={label}
                        value={Number.isFinite(bounds[key]) ? bounds[key] : ''}
                        min={cpu ? 1 : (selectedRuntime?.memory_slot_mib ?? 1)}
                        step={cpu ? undefined : selectedRuntime?.memory_slot_mib}
                        disabled={sizingDisabled}
                        onChange={(event) =>
                          changeBounds({ ...bounds, [key]: event.currentTarget.valueAsNumber })
                        }
                      />
                    </label>
                  );
                })}
                {sizingValid ? (
                  <p role="status">{sizingSummary(bounds)}</p>
                ) : (
                  <p role="alert">
                    {presets
                      ? '当前组合不可用。请从计算规格中选择一组匹配的 CPU 和内存值。'
                      : '请填写四个正整数，并核对上下限及内存步长。'}
                  </p>
                )}
              </div>
            ))}
          {matching.length > 0 && (
            <div className="sizing-review">
              <p role="status">
                同版本、同地域有其他规格支持 {resourceRange(bounds)}。切换会保留填写值。
              </p>
              {matching.map((row) => (
                <button
                  className="button"
                  type="button"
                  key={runtimeIdentity(row)}
                  disabled={sizingDisabled}
                  onClick={() => {
                    const key = runtimeIdentity(row);
                    drafts.current.set(key, computeRequest(bounds));
                    setRuntimeKey(key);
                    if (catalogReview === 'confirmed') setCatalogReview('confirm');
                    setBounds(computeRequest(bounds));
                    setRejectedRuntime(undefined);
                    setError('');
                    setRefreshNotice('已切换规格，计算资源保持不变。请确认后再提交。');
                    resetKey();
                  }}
                >
                  使用 {computeChoiceLabel(row)}
                </button>
              ))}
            </div>
          )}
          {(kind !== 'branch' || withEndpoint) &&
            (!defaults.enabled || defaults.ready) &&
            chosen && (
              <div className="lifecycle-panel" role="group" aria-label="新实例空闲策略">
                <p>
                  <strong>空闲自动暂停</strong>
                </p>
                {idleBase && idleLimits(idleCap) ? (
                  <>
                    <p>
                      {defaults.enabled ? '项目空闲策略' : '平台空闲策略'} · {idleSummary(idleBase)}
                    </p>
                    {defaults.enabled ? (
                      <>
                        {overrideIdle && idleDraft ? (
                          <IdleFields
                            capability={idleCap}
                            value={idleDraft}
                            disabled={sizingDisabled}
                            onChange={(next) => {
                              setIdleDraft(next);
                              resetKey();
                            }}
                          />
                        ) : (
                          <>
                            <p>本次继承项目空闲策略。调整计算规格不会更改此选择。</p>
                            {idleReason(idleCap) && <p role="status">{idleReason(idleCap)}</p>}
                          </>
                        )}
                        <button
                          type="button"
                          className="button"
                          disabled={sizingDisabled || (!overrideIdle && !canEditIdle(idleCap))}
                          onClick={toggleIdle}
                        >
                          {overrideIdle ? '恢复继承空闲策略' : '仅本次设置空闲策略'}
                        </button>
                        {idleWarning && (
                          <p role="alert">{idleWarning} 请检查本次空闲设置或重新读取项目默认值。</p>
                        )}
                      </>
                    ) : (
                      <p>{idleReason(idleCap)}此创建入口不支持单独设置空闲策略。</p>
                    )}
                    <IdleImpact />
                  </>
                ) : (
                  <p role="status">{idleWarning || '未读取到完整的空闲策略信息，不能在此设置。'}</p>
                )}
              </div>
            )}
          {catalogReview && catalogReview !== 'refresh' && selectedRuntime && (
            <label className="create-field">
              <input
                type="checkbox"
                checked={catalogReview === 'confirmed'}
                disabled={fieldsLocked}
                onChange={(event) =>
                  setCatalogReview(event.target.checked ? 'confirmed' : 'confirm')
                }
              />
              我已确认更新后的规格
            </label>
          )}
          <div className="create-actions">
            <button className="button" type="button" onClick={requestClose} disabled={busy}>
              关闭
            </button>
            <button
              className="button primary"
              data-catalog-version={selection?.catalog_version}
              disabled={
                busy ||
                !!operation ||
                branchUnavailable ||
                !sizingValid ||
                (selectRuntime && !selectedRuntime) ||
                (kind === 'branch' &&
                  (!parentFunctions ||
                    !!functionPolicyError ||
                    (parentFunctions.enabled &&
                      parentFunctions.count > 0 &&
                      functionPolicy === 'inherit_paused' &&
                      (!functionConsent ||
                        (pointKind !== 'current' && !historicalFunctionConsent))))) ||
                (kind === 'branch' &&
                  pointKind !== 'current' &&
                  (!window || !point || !!windowError))
              }
            >
              {busy && !rejectedRuntime ? '正在调谐…' : '创建并验证'}
            </button>
          </div>
        </form>
        {operation && (
          <div className="create-progress" aria-live="polite">
            <strong>
              操作 {operation.id} · {operation.state}
            </strong>
            {operation.steps?.map((step) => (
              <div key={step.ordinal}>
                <span>
                  {step.state === 'succeeded' ? '✓' : step.state === 'failed' ? '!' : '·'}
                </span>{' '}
                {step.name}
              </div>
            ))}
            {trackingNotice && <p role="status">{trackingNotice}</p>}
            {!busy && ['queued', 'running', 'retry_wait'].includes(operation.state) && (
              <button className="button" onClick={continueTracking}>
                继续查询操作
              </button>
            )}
            {operation.state === 'failed' && operation.retryable && (
              <button className="button" onClick={retry} disabled={busy}>
                重试原操作
              </button>
            )}
          </div>
        )}
        {error && (
          <p className="form-error" role="alert">
            {error}
          </p>
        )}
        {refreshNotice && <p role="status">{refreshNotice}</p>}
        {refreshRuntime && !operation && !awaitingReceipt && (
          <button className="button" type="button" onClick={refreshSizing} disabled={busy}>
            重新获取可用规格
          </button>
        )}
      </section>
    </div>
  );
}
