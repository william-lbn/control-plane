import { useEffect, useRef, useState } from 'react';
import type { FormEvent } from 'react';
import { api, projectPath, route } from '../../api';
import type { Branch, Endpoint, Operation, Page } from '../../api';
import { Empty, PageHeading } from '../../shared/ui';
import { newRequestKey } from '../../shared/requestKey';
import { CatalogRename } from './CatalogRename';
import { ConnectionDefaults } from './ConnectionDefaults';
import { CatalogIdentities } from './CatalogIdentities';
import { DefaultDatabaseOwner } from './DefaultDatabaseOwner';
import { CatalogPlatformIdentities } from './CatalogPlatformIdentities';

type CatalogItem = {
  name: string;
  owner?: string;
  size_bytes?: number;
  managed: boolean;
  protected: boolean;
  state: string;
  superuser?: boolean;
  version_token?: string;
  default_owner_dependency?: boolean;
  management_excluded?: boolean;
};

function initialCatalogBranch(projectId: string, branches: Branch[]) {
  const available = branches.filter((b) => b.project_id === projectId && b.state === 'ready');
  try {
    const remembered = sessionStorage.getItem('neon-control:catalog-branch:' + projectId);
    if (available.some((b) => b.id === remembered)) return remembered!;
  } catch {
    /* Storage restrictions must not block directory management. */
  }
  return available.find((b) => b.is_default)?.id || available[0]?.id || '';
}

export function Catalog({
  projectId,
  branches,
  endpoints,
  canEdit,
  canAdmin,
  showError,
}: {
  projectId: string;
  branches: Branch[];
  endpoints: Endpoint[];
  canEdit: boolean;
  canAdmin: boolean;
  showError: (error: unknown) => void;
}) {
  const [branch, setBranch] = useState(() => initialCatalogBranch(projectId, branches));
  const [roles, setRoles] = useState<CatalogItem[]>([]);
  const [databases, setDatabases] = useState<CatalogItem[]>([]);
  const [roleName, setRoleName] = useState('');
  const [password, setPassword] = useState('');
  const [databaseName, setDatabaseName] = useState('');
  const [owner, setOwner] = useState('');
  const [rotateName, setRotateName] = useState('');
  const [rotatePassword, setRotatePassword] = useState('');
  const [transferDatabase, setTransferDatabase] = useState('');
  const [transferOwner, setTransferOwner] = useState('');
  const [busy, setBusy] = useState(false);
  const [ownerReserved, setOwnerReserved] = useState(false);
  const [loading, setLoading] = useState(true);
  const [operation, setOperation] = useState<Operation | null>(null);
  const scopeEpoch = useRef(0);
  const path = `${projectPath(projectId)}/branches/${encodeURIComponent(branch)}`;
  useEffect(() => {
    if (!branches.some((b) => b.project_id === projectId && b.state === 'ready' && b.id === branch))
      setBranch(initialCatalogBranch(projectId, branches));
  }, [projectId, branches, branch]);
  async function load(epoch = scopeEpoch.current) {
    const [r, d] = await Promise.all([
      api<Page<CatalogItem>>(path + '/roles'),
      api<Page<CatalogItem>>(path + '/databases'),
    ]);
    if (epoch !== scopeEpoch.current) return;
    setRoles(r.items);
    setDatabases(d.items);
    setLoading(false);
  }
  useEffect(() => {
    scopeEpoch.current++;
    setBusy(false);
    setOwnerReserved(false);
    let cancelled = false;
    setLoading(true);
    setRoles([]);
    setDatabases([]);
    setOperation(null);
    setPassword('');
    setRotatePassword('');
    setOwner('');
    setRotateName('');
    setTransferDatabase('');
    setTransferOwner('');
    if (canEdit && branch)
      Promise.all([
        api<Page<CatalogItem>>(path + '/roles'),
        api<Page<CatalogItem>>(path + '/databases'),
      ])
        .then(([r, d]) => {
          if (!cancelled) {
            setRoles(r.items);
            setDatabases(d.items);
            setLoading(false);
          }
        })
        .catch((e) => {
          if (!cancelled) {
            setLoading(false);
            showError(e);
          }
        });
    return () => {
      cancelled = true;
      scopeEpoch.current++;
    };
  }, [projectId, branch, canEdit]);
  async function mutate(
    kind: string,
    method: string,
    body?: Record<string, string>,
    headers: Record<string, string> = {},
  ) {
    const epoch = scopeEpoch.current;
    setBusy(true);
    setOperation(null);
    try {
      const result = await api<{ operation: Operation }>(path + '/' + kind, {
        method,
        body: body ? JSON.stringify(body) : undefined,
        headers: { 'Idempotency-Key': newRequestKey(), ...headers },
      });
      if (epoch !== scopeEpoch.current) return;
      if (kind === 'roles' && method === 'POST')
        setPassword((value) => (value === body?.password ? '' : value));
      if (kind.startsWith('roles/') && method === 'PATCH')
        setRotatePassword((value) => (value === body?.password ? '' : value));
      setOperation(result.operation);
      const deadline = Date.now() + 490000;
      let current = result.operation;
      while (current.state !== 'succeeded' && current.state !== 'failed') {
        if (Date.now() > deadline) throw new Error('操作仍在执行，请在操作记录中查看结果。');
        await new Promise((resolve) => setTimeout(resolve, 2000));
        current = await api<Operation>(projectPath(projectId) + '/operations/' + current.id);
        if (epoch !== scopeEpoch.current) return;
        setOperation(current);
      }
      if (current.state === 'failed')
        throw new Error(`${current.error_message || '调谐失败'} · ${current.id}`);
      await load(epoch);
      if (epoch !== scopeEpoch.current) return;
      if (kind.startsWith('databases/') && method === 'PATCH')
        setTransferOwner((value) => (value === body?.owner ? '' : value));
      // A completed role refresh must not erase a database form entered while
      // load() is pending. Clear only the submitted form, retaining newer edits.
      if (kind === 'roles' && method === 'POST')
        setRoleName((value) => (value === body?.name ? '' : value));
      if (kind === 'databases' && method === 'POST')
        setDatabaseName((value) => (value === body?.name ? '' : value));
    } catch (e) {
      if (epoch === scopeEpoch.current) showError(e);
    } finally {
      if (epoch === scopeEpoch.current) setBusy(false);
    }
  }
  if (!canEdit)
    return (
      <Empty
        title="需要 Editor 或 Admin 权限"
        message="数据库目录读取及管理会使用分支的读写 Compute。"
      />
    );
  const editableRoles = roles.filter((r) => r.managed && !r.protected && r.state === 'ready');
  const writerSuspended = endpoints.some(
    (endpoint) =>
      endpoint.project_id === projectId &&
      endpoint.branch_id === branch &&
      endpoint.endpoint_type === 'read_write' &&
      endpoint.state === 'suspended' &&
      endpoint.observed_state === 'suspended',
  );
  return (
    <>
      <PageHeading
        kicker="PROJECT / DATABASES & ROLES"
        title="数据库与角色"
        description="角色和数据库属于分支。管理操作通过内部身份和 Neon Proxy 执行，并同步所有 Endpoint 的冷启动配置。"
        action={
          <button
            className="button"
            disabled={busy || loading}
            onClick={() => void load().catch(showError)}
          >
            刷新目录
          </button>
        }
      />
      <div className="selector-row">
        <label>
          管理分支
          <select
            aria-label="管理分支"
            value={branch}
            disabled={busy}
            onChange={(e) => {
              setBranch(e.target.value);
              try {
                sessionStorage.setItem('neon-control:catalog-branch:' + projectId, e.target.value);
              } catch {
                /* Optional preference only. */
              }
            }}
          >
            {branches
              .filter((b) => b.project_id === projectId && b.state === 'ready')
              .map((b) => (
                <option key={b.id} value={b.id}>
                  {b.name}
                </option>
              ))}
          </select>
        </label>
        {writerSuspended ? (
          <span>
            分支的读写 Compute 已暂停。<a href={route(projectId, 'compute')}>查看唤醒操作</a>
          </span>
        ) : (
          <span>{loading ? '正在读取目录…' : '通过读写 Endpoint 管理'}</span>
        )}
      </div>
      {operation && (
        <div className="panel catalog-operation" role="status">
          <strong>操作状态：{operation.state}</strong>
          <small>{operation.id}</small>
          <div>
            {operation.steps.map((s) => (
              <span className="tag" key={s.ordinal}>
                {s.name} · {s.state}
              </span>
            ))}
          </div>
        </div>
      )}
      <ConnectionDefaults
        key={path + '/defaults'}
        path={path}
        roles={roles}
        databases={databases}
        canAdmin={canAdmin}
        disabled={busy || loading}
        onBusy={setBusy}
      />
      <DefaultDatabaseOwner
        key={path + '/default-owner'}
        path={path}
        canAdmin={canAdmin}
        disabled={busy || loading}
        onBusy={setBusy}
        onReserved={setOwnerReserved}
        onComplete={() => load()}
      />
      <CatalogRename
        key={path}
        path={path}
        projectId={projectId}
        roles={roles.filter((r) => !r.default_owner_dependency)}
        databases={databases}
        canAdmin={canAdmin}
        disabled={busy || loading || ownerReserved || !canEdit}
        onBusy={setBusy}
        onComplete={() => load()}
      />
      <CatalogIdentities
        key={path + '/identities'}
        path={path}
        canAdmin={canAdmin}
        disabled={busy || loading}
        onBusy={setBusy}
      />
      <CatalogPlatformIdentities
        key={path + '/platform-identities'}
        path={path}
        canAdmin={canAdmin}
        disabled={busy || !canEdit}
        onBusy={setBusy}
      />
      <div className="identity-grid">
        <form
          className="panel"
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            const selected = databases.find((d) => d.name === transferDatabase);
            if (selected?.version_token)
              void mutate(
                'databases/' + encodeURIComponent(transferDatabase),
                'PATCH',
                { owner: transferOwner },
                { 'If-Match': `"${selected.version_token}"` },
              );
          }}
        >
          <div className="panel-heading">
            <h2>变更数据库 Owner</h2>
            <span>原数据库 · 保留数据</span>
          </div>
          <p className="subtle-note">
            仅支持 API 管理的非系统数据库及角色。同步所有 Compute 冷启动配置；数据库内表和 Schema 的
            Owner、ACL 保持 PostgreSQL 原有语义。
          </p>
          <label>
            变更 Owner 的数据库
            <select
              aria-label="变更 Owner 的数据库"
              value={transferDatabase}
              disabled={busy || ownerReserved || loading || !canEdit}
              onChange={(e) => {
                setTransferDatabase(e.target.value);
                setTransferOwner('');
              }}
            >
              <option value="">选择数据库</option>
              {databases
                .filter(
                  (d) =>
                    d.managed &&
                    !d.protected &&
                    d.state === 'ready' &&
                    roles.some((r) => r.name === d.owner && r.managed && !r.protected),
                )
                .map((d) => (
                  <option key={d.name} value={d.name}>
                    {d.name} · {d.owner}
                  </option>
                ))}
            </select>
          </label>
          <label>
            新的数据库 Owner
            <select
              aria-label="新的数据库 Owner"
              value={transferOwner}
              disabled={busy || ownerReserved || loading || !canEdit}
              onChange={(e) => setTransferOwner(e.target.value)}
            >
              <option value="">选择 Owner</option>
              {roles
                .filter(
                  (r) =>
                    r.managed &&
                    !r.protected &&
                    r.state === 'ready' &&
                    r.name !== databases.find((d) => d.name === transferDatabase)?.owner,
                )
                .map((r) => (
                  <option key={r.name} value={r.name}>
                    {r.name}
                  </option>
                ))}
            </select>
          </label>
          <button
            className="button primary"
            disabled={
              busy ||
              ownerReserved ||
              loading ||
              !canEdit ||
              !transferOwner ||
              !databases.find((d) => d.name === transferDatabase)?.version_token
            }
          >
            保存数据库 Owner
          </button>
        </form>
        <form
          className="panel"
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            void mutate('roles', 'POST', { name: roleName, password });
          }}
        >
          <div className="panel-heading">
            <h2>创建数据库角色</h2>
            <span>Console / API 角色</span>
          </div>
          <p className="subtle-note">
            角色为 NOSUPERUSER，并加入 neon_superuser；具备创建数据库、角色和 BYPASSRLS
            权限。面向应用的最小权限角色可使用 SQL 创建。
          </p>
          <label>
            新角色名称
            <input
              required
              maxLength={63}
              value={roleName}
              onChange={(e) => setRoleName(e.target.value)}
            />
          </label>
          <label>
            新角色密码
            <input
              required
              type="password"
              minLength={12}
              maxLength={256}
              autoComplete="new-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
          </label>
          <button
            className="button primary"
            disabled={busy || ownerReserved || loading || !roleName || password.length < 12}
          >
            创建角色
          </button>
        </form>
        <form
          className="panel"
          onSubmit={(e: FormEvent) => {
            e.preventDefault();
            void mutate('databases', 'POST', { name: databaseName, owner });
          }}
        >
          <div className="panel-heading">
            <h2>创建数据库</h2>
            <span>独立 Owner</span>
          </div>
          <label>
            新数据库名称
            <input
              required
              maxLength={63}
              value={databaseName}
              onChange={(e) => setDatabaseName(e.target.value)}
            />
          </label>
          <label>
            数据库 Owner
            <select
              aria-label="数据库 Owner"
              required
              value={owner}
              onChange={(e) => setOwner(e.target.value)}
            >
              <option value="">选择角色</option>
              {editableRoles.map((r) => (
                <option key={r.name} value={r.name}>
                  {r.name}
                </option>
              ))}
            </select>
          </label>
          <button
            className="button primary"
            disabled={busy || ownerReserved || loading || !databaseName || !owner}
          >
            创建数据库
          </button>
        </form>
      </div>
      <div className="table-card">
        <table>
          <thead>
            <tr>
              <th>数据库</th>
              <th>Owner</th>
              <th>大小</th>
              <th>状态</th>
              <th>管理</th>
            </tr>
          </thead>
          <tbody>
            {databases.map((d) => (
              <tr key={d.name}>
                <td>
                  <strong>{d.name}</strong>
                </td>
                <td>{d.owner || '—'}</td>
                <td>
                  {d.size_bytes === undefined
                    ? '—'
                    : `${(d.size_bytes / 1024 / 1024).toFixed(1)} MiB`}
                </td>
                <td>{d.state}</td>
                <td>
                  <button
                    className="text-button"
                    aria-label={`删除数据库 ${d.name}`}
                    disabled={
                      busy || ownerReserved || !d.managed || d.protected || d.state !== 'ready'
                    }
                    onClick={() => {
                      if (
                        confirm(
                          `删除数据库 ${d.name}？其中的数据将删除；存在活动连接时操作会拒绝执行。`,
                        )
                      )
                        void mutate('databases/' + encodeURIComponent(d.name), 'DELETE');
                    }}
                  >
                    删除
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <div className="table-card">
        <table>
          <thead>
            <tr>
              <th>角色</th>
              <th>身份</th>
              <th>状态</th>
              <th>管理</th>
            </tr>
          </thead>
          <tbody>
            {roles.map((r) => (
              <tr key={r.name}>
                <td>
                  <strong>{r.name}</strong>
                </td>
                <td>
                  {r.management_excluded
                    ? '保留的外部 SQL 角色'
                    : r.protected
                      ? '内部 / 保留角色'
                      : r.managed
                        ? 'Console / API 角色'
                        : 'SQL 创建的角色'}
                  {r.superuser && ' · PostgreSQL SUPERUSER'}
                </td>
                <td>{r.management_excluded ? '原身份不匹配 · 平台管理已隔离' : r.state}</td>
                <td>
                  <button
                    className="text-button"
                    aria-label={`删除角色 ${r.name}`}
                    disabled={
                      busy ||
                      ownerReserved ||
                      !r.managed ||
                      r.protected ||
                      r.default_owner_dependency ||
                      r.state !== 'ready'
                    }
                    onClick={() => {
                      if (confirm(`删除角色 ${r.name}？存在对象所有权或授权依赖时会拒绝执行。`))
                        void mutate('roles/' + encodeURIComponent(r.name), 'DELETE');
                    }}
                  >
                    删除
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <form
        className="panel"
        onSubmit={(e) => {
          e.preventDefault();
          void mutate('roles/' + encodeURIComponent(rotateName), 'PATCH', {
            password: rotatePassword,
          });
        }}
      >
        <div className="panel-heading">
          <h2>轮换角色密码</h2>
          <span>同步 Writer、Reader 与冷启动配置</span>
        </div>
        <label>
          密码轮换角色
          <select
            aria-label="密码轮换角色"
            required
            value={rotateName}
            onChange={(e) => setRotateName(e.target.value)}
          >
            <option value="">选择角色</option>
            {editableRoles.map((r) => (
              <option key={r.name} value={r.name}>
                {r.name}
              </option>
            ))}
          </select>
        </label>
        <label>
          轮换后密码
          <input
            type="password"
            required
            minLength={12}
            maxLength={256}
            autoComplete="new-password"
            value={rotatePassword}
            onChange={(e) => setRotatePassword(e.target.value)}
          />
        </label>
        <button
          className="button primary"
          disabled={busy || ownerReserved || loading || !rotateName || rotatePassword.length < 12}
        >
          轮换密码
        </button>
      </form>
    </>
  );
}
