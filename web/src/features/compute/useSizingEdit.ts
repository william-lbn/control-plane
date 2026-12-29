import { useEffect, useRef, useState } from 'react';
import { api, ApiError, endpointPath, projectPath } from '../../api';
import type { Endpoint, User } from '../../api';
import { followOperation } from '../../shared/followOperation';
import { newRequestKey } from '../../shared/requestKey';
import type { Bounds } from './sizing';
import { sizingSummary } from './sizing';
import { stateLabel } from '../../shared/ui';
import type { EditScope, SizingEdit } from './sizingEdit';
import {
  checkedSizingOperation,
  confirmedSizing,
  editStorageKey,
  readSizingEdit,
  savedBounds,
} from './sizingEdit';

type Session = { scope: EditScope; pending?: SizingEdit };
type Draft = { version: number; value: Bounds };

// Independent of the periodic endpoint refresh. A different version requires
// a fresh comparison. An accepted operation can only be observed by its ID.
export function useSizingEdit(
  project: string,
  endpoint: Endpoint | undefined,
  onChanged: () => Promise<void>,
  setBusy: (value: boolean) => void,
) {
  const id = endpoint?.id;
  const [session, setSession] = useState<Session>();
  const [draft, setDraft] = useState<Draft>();
  const [message, setMessage] = useState('');
  const inFlight = useRef<AbortController | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    setSession(undefined);
    setDraft(undefined);
    setMessage('');
    if (!id) return;
    async function load(endpoint: string) {
      const { user } = await api<{ user: User }>('/api/v1/session', {
        cache: 'no-store',
        signal: controller.signal,
      });
      controller.signal.throwIfAborted();
      if (!user?.id) throw new Error('未能核实当前账号。');
      const scope = { actor: user.id, project, endpoint };
      const saved = sessionStorage.getItem(editStorageKey(scope));
      const pending = saved ? readSizingEdit(saved, scope) : undefined;
      setSession({ scope, pending });
    }
    load(id).catch(() => {
      if (!controller.signal.aborted)
        setMessage('无法读取此账号的调整回执，请检查浏览器会话存储并核对操作记录后刷新。');
    });
    return () => {
      controller.abort();
      if (inFlight.current) {
        inFlight.current.abort();
        setBusy(false);
      }
    };
  }, [id, project]);

  const scope = session?.scope;
  const ready =
    !!scope &&
    scope.endpoint === id &&
    scope.project === project &&
    endpoint?.project_id === project &&
    Number.isSafeInteger(endpoint.version) &&
    endpoint.version > 0;
  const pending = ready ? session?.pending : undefined;
  const baseline = savedBounds(endpoint);
  const value = pending?.after ?? (ready ? draft?.value : undefined) ?? baseline;

  async function save() {
    if (!ready || !scope || !endpoint || !value || inFlight.current) return;
    const after = savedBounds(value);
    if (!pending && (!baseline || !after)) return;
    const warning = '调整可能重启实例并中断连接。提高边界可能增加资源消耗。';
    if (
      !pending?.operation &&
      !window.confirm(
        [
          pending ? '按原请求标识核对这次调整？' : '确认调整当前计算实例？',
          endpoint.selector,
          '原设置 · ' + sizingSummary(pending?.before ?? baseline!),
          '新设置 · ' + sizingSummary(pending?.after ?? after!),
          warning,
        ].join('\n'),
      )
    )
      return;
    const controller = new AbortController();
    const { signal } = controller;
    inFlight.current = controller;
    setBusy(true);
    setMessage('');
    const storage = editStorageKey(scope);
    const target = endpointPath(project, scope.endpoint);
    let submitting = false;
    const record = (edit?: SizingEdit) => {
      if (edit) sessionStorage.setItem(storage, JSON.stringify({ ...scope, ...edit }));
      else sessionStorage.removeItem(storage);
      setSession({ scope, pending: edit });
    };
    try {
      let edit: SizingEdit = pending ?? {
        version: endpoint.version,
        before: baseline!,
        after: after!,
        key: newRequestKey(),
      };
      if (!edit.operation) {
        // Persist before the first write. Only this explicit click can send a
        // PATCH, including when the previous reply never reached the browser.
        const account = await api<{ user: User }>('/api/v1/session', { cache: 'no-store', signal });
        signal.throwIfAborted();
        if (account.user?.id !== scope.actor) throw new Error('当前账号已更换，请刷新页面。');
        record(edit);
        submitting = true;
        const accepted = await api<{ operation: unknown }>(target, {
          method: 'PATCH',
          headers: { 'Idempotency-Key': edit.key, 'If-Match': '"' + edit.version + '"' },
          body: JSON.stringify({ autoscaling: edit.after }),
          signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
        });
        submitting = false;
        signal.throwIfAborted();
        const op = checkedSizingOperation(accepted.operation, scope, edit);
        edit = { ...edit, operation: op.id };
        record(edit);
      }
      const operation = edit.operation!;
      const final = await followOperation({
        id: operation,
        signal,
        read: async (request) =>
          checkedSizingOperation(
            await api(projectPath(project) + '/operations/' + encodeURIComponent(operation), {
              cache: 'no-store',
              signal: request,
            }),
            scope,
            edit,
          ),
        onValue: (op) => setMessage('调整状态 · ' + stateLabel(op.state)),
      });
      signal.throwIfAborted();
      if (!final) {
        setMessage('暂未收到终态，可继续查询原操作。');
        return;
      }
      if (final.state !== 'succeeded') {
        record();
        setDraft({ version: edit.version, value: edit.after });
        setMessage(final.error_message || '原操作未完成，请核对操作记录。');
        return;
      }
      const actual = await api<Endpoint>(target, { cache: 'no-store', signal });
      signal.throwIfAborted();
      if (
        !savedBounds(actual) ||
        actual.project_id !== scope.project ||
        actual.id !== scope.endpoint ||
        !Number.isSafeInteger(actual.version) ||
        actual.version <= edit.version
      )
        throw new Error('尚未读到本次调整后的配置，请继续查询原调整。');
      const confirmed = confirmedSizing(actual, scope, edit);
      record();
      setDraft(confirmed ? undefined : { version: edit.version, value: edit.after });
      setMessage(
        confirmed
          ? '已回读配置 v' + actual.version + ' · ' + sizingSummary(edit.after)
          : '原操作已结束，当前实例配置与提交值不一致。请核对配置版本和操作记录。',
      );
      await onChanged();
    } catch (error) {
      if (signal.aborted) return;
      if (
        submitting &&
        error instanceof ApiError &&
        [400, 403, 404, 409, 412, 422].includes(error.status)
      ) {
        record();
        setDraft({ version: pending?.version ?? endpoint.version, value });
        if (error.code === 'invalid_scaling_bounds') {
          setMessage('该实例不支持此资源组合。请检查计算边界和内存步长，或取消调整恢复原值。');
          return;
        }
        if (error.status === 412) {
          setMessage('配置已更新。已保留本次输入，请对照新版本重新确认。');
          await onChanged();
          return;
        }
      }
      setMessage(error instanceof Error ? error.message : '未能核实调整结果，请查看操作记录。');
    } finally {
      inFlight.current = null;
      if (!signal.aborted) setBusy(false);
    }
  }

  return {
    value,
    baseline,
    pending,
    ready,
    message,
    save,
    changedVersion: draft && endpoint && draft.version !== endpoint.version,
    change(next?: Bounds) {
      if (!ready || !endpoint || pending) return;
      setDraft(next ? { version: endpoint.version, value: next } : undefined);
      setMessage('');
    },
  };
}
