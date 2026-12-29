import { useEffect, useRef, useState } from 'react';
import { api, ApiError, endpointPath } from '../../api';
import type { Endpoint, IdlePolicy } from '../../api';
import { confirmedIdle, idleIssue, idleRequest, sameIdle } from './idlePolicy';

type Edit = {
  draft?: IdlePolicy;
  version?: number;
  denied?: boolean;
  refresh?: boolean;
  review?: boolean;
  message?: string;
  readback?: Endpoint;
  observed?: Endpoint;
};

// A lifecycle PATCH is synchronous. Never repeat it to recover a lost reply.
// Re-read the selected endpoint before offering another versioned change.
export function useIdleEdit(
  project: string,
  endpoint: Endpoint | undefined,
  locked: boolean,
  setBusy: (value: boolean) => void,
  onChanged: () => Promise<void>,
) {
  const key = JSON.stringify([project, endpoint?.id]);
  const [edits, setEdits] = useState<Map<string, Edit>>(new Map());
  const request = useRef<AbortController | null>(null);
  useEffect(
    () => () => {
      if (request.current) {
        request.current.abort();
        request.current = null;
        setBusy(false);
      }
    },
    [key, setBusy],
  );
  const edit = edits.get(key);
  const current =
    endpoint &&
    edit?.readback &&
    (edit.readback.version > endpoint.version ||
      (edit.observed === endpoint && edit.readback.version === endpoint.version))
      ? edit.readback
      : endpoint;
  const validTarget =
    !!current &&
    current.project_id === project &&
    Number.isSafeInteger(current.version) &&
    current.version > 0;
  const value = edit?.draft ?? (current && idleRequest(current));
  const changed = !!value && !sameIdle(value, current);
  const review = !!edit?.draft && (edit.review || edit.version !== current?.version);
  const disabled =
    locked ||
    !validTarget ||
    current?.state !== 'active' ||
    current.workload_kind !== 'neonvm' ||
    !!edit?.denied ||
    !!edit?.refresh ||
    !!review;
  const canSave =
    !disabled && changed && !!value && !idleIssue(value, current?.lifecycle_capability);

  function update(next: Edit) {
    setEdits((previous) => new Map(previous).set(key, next));
  }
  function change(draft: IdlePolicy) {
    if (!disabled && current)
      update({
        draft,
        version: current.version,
        observed: edit?.observed,
        readback: edit?.readback,
      });
  }
  function reset(keep: boolean) {
    if (!current || request.current || edit?.refresh) return;
    update({
      observed: edit?.observed,
      readback: edit?.readback,
      denied: edit?.denied,
      version: current.version,
      draft: keep ? edit?.draft : undefined,
    });
  }

  async function submit(readOnly: boolean) {
    if (
      !current ||
      !validTarget ||
      !value ||
      request.current ||
      (readOnly ? !edit?.refresh : !canSave)
    )
      return;
    const controller = new AbortController();
    const { signal } = controller;
    request.current = controller;
    setBusy(true);
    const target = endpointPath(project, current.id);
    const base = {
      project_id: project,
      id: current.id,
      version: readOnly ? edit!.version! : current.version,
    };
    const draft = idleRequest(value);
    const saved = {
      version: base.version,
      draft,
      observed: edit?.observed,
      readback: edit?.readback,
    };
    update({
      ...saved,
      refresh: true,
      message: readOnly ? '正在核对已保存的策略…' : '正在保存并核对空闲策略…',
    });
    let writing = !readOnly;
    try {
      if (!readOnly) {
        const applied = await api<Endpoint>(target + '/lifecycle', {
          method: 'PATCH',
          headers: { 'If-Match': '"' + base.version + '"' },
          body: JSON.stringify(draft),
          signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
        });
        writing = false;
        signal.throwIfAborted();
        if (!confirmedIdle(base, draft, applied)) throw new Error('保存结果与原策略不符。');
      }
      const actual = await api<Endpoint>(target, {
        cache: 'no-store',
        signal: AbortSignal.any([signal, AbortSignal.timeout(10000)]),
      });
      signal.throwIfAborted();
      if (
        actual.project_id !== project ||
        actual.id !== base.id ||
        !Number.isSafeInteger(actual.version) ||
        actual.version < current.version ||
        typeof actual.scale_to_zero !== 'boolean' ||
        !Number.isSafeInteger(actual.idle_timeout_seconds) ||
        actual.idle_timeout_seconds <= 0
      )
        throw new Error('实例读取结果无效。');
      if (confirmedIdle(base, draft, actual)) {
        update({
          observed: endpoint,
          readback: actual,
          message: '已回读空闲设置 v' + actual.version + '。',
        });
      } else {
        update({
          ...saved,
          observed: endpoint,
          readback: actual,
          review: true,
          message: '已读取当前实例。请核对配置版本和已保存的空闲策略。',
        });
      }
      await onChanged();
    } catch (reason) {
      if (signal.aborted) return;
      if (reason instanceof ApiError && [401, 403, 404].includes(reason.status)) {
        update({
          ...saved,
          denied: true,
          message: '无法访问或修改此实例。已保留输入，请核对权限和实例状态。',
        });
      } else if (
        writing &&
        reason instanceof ApiError &&
        [400, 409, 412, 422].includes(reason.status)
      ) {
        update({
          ...saved,
          refresh: true,
          message:
            reason.status === 412
              ? '实例版本已变化。请先读取最新配置。'
              : '空闲策略暂时无法应用。请读取最新的能力范围及实例状态。',
        });
      } else {
        update({
          ...saved,
          refresh: true,
          message: '尚未核实保存结果。请重新读取实例配置，核对时不会重复保存。',
        });
      }
    } finally {
      if (request.current === controller) {
        request.current = null;
        setBusy(false);
      }
    }
  }
  return {
    current,
    value,
    change,
    disabled,
    canSave,
    review,
    reset,
    submit,
    changed: !!edit?.draft,
    pending: !!edit?.refresh,
    message: edit?.message,
  };
}
