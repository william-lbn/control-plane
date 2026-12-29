import type { Endpoint, IdlePolicy, LifecycleCapability } from '../../api';

const reasons: Record<string, string> = {
  creation_disabled: '当前环境未开放计算实例创建。',
  dsga_resume_disabled: '此环境未启用计算唤醒。',
  dsga_auto_suspend_disabled: '此环境未启用自动暂停。',
  dsga_supply_required: '此规格缺少唤醒所需的资源配置。',
  runtime_unavailable: '运行环境暂时不可用。',
  legacy_auto_suspend_disabled: '此旧版实例未开放自动暂停。',
  endpoint_not_active: '实例运行后才能调整空闲策略。',
  suspension_pending: '暂停请求尚未结束，请等待操作完成。',
  metadata_unavailable: '暂时无法确认空闲策略配置。',
};

function positive(seconds: number) {
  return Number.isSafeInteger(seconds) && seconds > 0;
}

export function idleTimeoutAllowed(seconds: number, cap: LifecycleCapability) {
  const { min_idle_timeout_seconds: min, max_idle_timeout_seconds: max, step_seconds: step } = cap;
  return positive(seconds) && seconds >= min && seconds <= max && (seconds - min) % step === 0;
}

export function idleLimits(cap?: LifecycleCapability): cap is LifecycleCapability {
  return (
    !!cap &&
    typeof cap.enabled === 'boolean' &&
    typeof cap.can_disable === 'boolean' &&
    typeof cap.default_scale_to_zero === 'boolean' &&
    typeof cap.reason === 'string' &&
    positive(cap.min_idle_timeout_seconds) &&
    positive(cap.max_idle_timeout_seconds) &&
    positive(cap.step_seconds) &&
    idleTimeoutAllowed(cap.default_idle_timeout_seconds, cap)
  );
}

export function idleReason(cap?: LifecycleCapability) {
  if (!idleLimits(cap)) return '暂时无法读取有效的空闲策略范围。';
  if (cap.enabled && cap.reason === 'available') return '';
  return Object.hasOwn(reasons, cap.reason) ? reasons[cap.reason] : '当前不能启用自动暂停。';
}

export function idleDefault(cap?: LifecycleCapability): IdlePolicy | undefined {
  if (idleLimits(cap))
    return {
      scale_to_zero: cap.default_scale_to_zero,
      idle_timeout_seconds: cap.default_idle_timeout_seconds,
    };
}

// Use a narrow copy when the response is a full Endpoint.
export function idleRequest(value: IdlePolicy): IdlePolicy {
  return { scale_to_zero: value.scale_to_zero, idle_timeout_seconds: value.idle_timeout_seconds };
}

export function sameIdle(a?: IdlePolicy, b?: IdlePolicy) {
  if (!a || !b) return a === b;
  return a.scale_to_zero === b.scale_to_zero && a.idle_timeout_seconds === b.idle_timeout_seconds;
}

export function idleSummary(value?: IdlePolicy) {
  if (!value || typeof value.scale_to_zero !== 'boolean' || !positive(value.idle_timeout_seconds)) {
    return '未读取到完整的空闲设置';
  }
  const seconds = value.idle_timeout_seconds + ' 秒';
  return value.scale_to_zero
    ? '已配置自动暂停 · 空闲 ' + seconds
    : '不自动暂停 · 超时值 ' + seconds;
}

export function idleIssue(value: IdlePolicy, cap?: LifecycleCapability) {
  if (!idleLimits(cap)) return idleReason(cap);
  if (typeof value.scale_to_zero !== 'boolean') return '请选择是否自动暂停。';
  if (value.scale_to_zero && idleReason(cap)) return idleReason(cap);
  if (!cap.can_disable) return idleReason(cap) || '当前不能更改自动暂停设置。';
  if (!idleTimeoutAllowed(value.idle_timeout_seconds, cap))
    return '请按允许的范围和步长填写整数秒数。';
  return '';
}

export function confirmedIdle(
  base: Pick<Endpoint, 'id' | 'project_id' | 'version'>,
  requested: IdlePolicy,
  result: Pick<
    Endpoint,
    'id' | 'project_id' | 'version' | 'scale_to_zero' | 'idle_timeout_seconds'
  >,
) {
  return (
    result.id === base.id &&
    result.project_id === base.project_id &&
    Number.isSafeInteger(result.version) &&
    result.version === base.version + 1 &&
    sameIdle(requested, result)
  );
}

export function canEditIdle(cap?: LifecycleCapability) {
  return idleLimits(cap) && cap.can_disable;
}
