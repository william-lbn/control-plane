import { useId } from 'react';
import type { IdlePolicy, LifecycleCapability } from '../../api';
import { idleIssue, idleLimits, idleReason, idleSummary } from './idlePolicy';

export function IdleFields({
  capability,
  value,
  disabled,
  onChange,
}: {
  capability?: LifecycleCapability;
  value: IdlePolicy;
  disabled: boolean;
  onChange: (next: IdlePolicy) => void;
}) {
  const hint = useId();
  const reason = idleReason(capability);
  if (!idleLimits(capability)) return <p role="status">{reason}</p>;
  const issue = idleIssue(value, capability);
  const timeout = value.idle_timeout_seconds;
  const canToggle = capability.can_disable && (value.scale_to_zero || !reason);
  const min = capability.min_idle_timeout_seconds;
  const max = capability.max_idle_timeout_seconds;
  return (
    <>
      <label className="create-check">
        <input
          type="checkbox"
          checked={value.scale_to_zero}
          disabled={disabled || !canToggle}
          aria-describedby={hint}
          onChange={(event) => onChange({ ...value, scale_to_zero: event.currentTarget.checked })}
        />
        空闲自动缩到 0
      </label>
      <label>
        空闲秒数
        <input
          type="number"
          inputMode="numeric"
          required
          min={min}
          max={max}
          step={capability.step_seconds}
          value={Number.isFinite(timeout) ? timeout : ''}
          aria-describedby={hint}
          disabled={disabled || !capability.can_disable || (value.scale_to_zero && !!reason)}
          onChange={(event) =>
            onChange({ ...value, idle_timeout_seconds: event.currentTarget.valueAsNumber })
          }
        />
      </label>
      <p id={hint}>
        允许 {min}–{max} 秒，每次调整 {capability.step_seconds} 秒。关闭后保留超时设置。
      </p>
      {reason && <p role="status">{reason}</p>}
      {issue && issue !== reason && <p role="alert">{issue}</p>}
      {!issue && <p>调整后 · {idleSummary(value)}</p>}
    </>
  );
}

export function IdleImpact() {
  return (
    <p>
      暂停会释放计算资源并保留分支数据。启用前请确认应用能接受连接中断和手动唤醒。
      负载下降时的缩容仍按 CPU 和内存边界执行。
    </p>
  );
}
