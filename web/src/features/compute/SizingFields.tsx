import { useId, useState } from 'react';
import {
  fixedBounds,
  isFixedSize,
  matchesBirthRange,
  memoryChoicesForMode,
  resourceRange,
  sizingIssue,
  sizingModes,
  sizingSummary,
} from './sizing';
import type { BirthChoices, Bounds } from './sizing';

export function SizingFields({
  value,
  limits,
  memoryStep,
  memoryTargets,
  birth,
  cpuLocked = false,
  disabled,
  onChange,
}: {
  value: Bounds;
  limits: Bounds;
  memoryStep: number;
  memoryTargets?: number[];
  birth?: BirthChoices;
  cpuLocked?: boolean;
  disabled: boolean;
  onChange: (bounds: Bounds) => void;
}) {
  const [fixed, setFixed] = useState(isFixedSize(value));
  const summaryId = useId();
  const helpId = useId();
  const description = `${summaryId} ${helpId}`;
  const choices = birth && memoryChoicesForMode(birth.ranges, fixed, limits);
  const modes = sizingModes(limits, cpuLocked, birth);
  const issue = sizingIssue(value, limits, memoryStep, memoryTargets, cpuLocked, birth);
  function selectMode(nextFixed: boolean) {
    const next = nextFixed
      ? fixedBounds({
          ...value,
          min_cpu_milli: Math.max(value.min_cpu_milli, birth?.maxCPUFloor ?? limits.min_cpu_milli),
        })
      : { ...value, max_cpu_milli: limits.max_cpu_milli, max_memory_mib: limits.max_memory_mib };
    if (birth) {
      const available = memoryChoicesForMode(birth.ranges, nextFixed, limits);
      if (!available.length) return;
      if (!matchesBirthRange(next, available)) Object.assign(next, available[0]);
      if (
        !nextFixed &&
        next.min_memory_mib === next.max_memory_mib &&
        next.min_cpu_milli === next.max_cpu_milli
      )
        next.min_cpu_milli = limits.min_cpu_milli;
    }
    setFixed(nextFixed);
    onChange(next);
  }
  function field(
    key: keyof Bounds,
    label: string,
    min: number,
    max: number,
    step: number,
    scale: number,
  ) {
    const cpu = scale === 1000;
    return (
      <label>
        {label}（{cpu ? 'vCPU' : 'GiB'}）
        <input
          type="number"
          required
          aria-label={label}
          aria-describedby={description}
          aria-invalid={issue?.field === (cpu ? 'cpu' : 'memory')}
          min={min / scale}
          max={max / scale}
          step={step / scale}
          value={value[key] ? value[key] / scale : ''}
          disabled={disabled}
          readOnly={min === max || (cpu && cpuLocked)}
          onChange={(event) => {
            const result = { ...value, [key]: Number(event.target.value) * scale };
            onChange(fixed ? fixedBounds(result) : result);
          }}
        />
      </label>
    );
  }
  return (
    <div className="form-grid create-bounds">
      <label>
        计算资源模式
        <select
          aria-label="计算资源模式"
          aria-describedby={description}
          value={fixed ? 'fixed' : 'auto'}
          disabled={disabled}
          onChange={(event) => selectMode(event.target.value === 'fixed')}
        >
          <option value="fixed" disabled={!modes.fixed}>
            固定规格
          </option>
          <option value="auto" disabled={!modes.auto}>
            自动伸缩
          </option>
        </select>
      </label>
      {field(
        'min_cpu_milli',
        fixed ? 'CPU' : '最小 CPU',
        fixed && birth ? birth.maxCPUFloor : limits.min_cpu_milli,
        limits.max_cpu_milli,
        250,
        1000,
      )}
      {!fixed &&
        field(
          'max_cpu_milli',
          '最大 CPU',
          birth?.maxCPUFloor ?? limits.min_cpu_milli,
          limits.max_cpu_milli,
          250,
          1000,
        )}
      {choices && (
        <label>
          {fixed ? '内存' : '内存伸缩范围'}（GiB）
          <select
            aria-label={fixed ? '内存' : '内存伸缩范围'}
            aria-describedby={description}
            aria-invalid={issue?.field === 'memory'}
            disabled={disabled}
            value={choices.findIndex((p) => matchesBirthRange(value, [p]))}
            onChange={(event) => {
              const pair = choices[Number(event.target.value)];
              if (pair) onChange({ ...value, ...pair });
            }}
          >
            {choices.map((p, i) => (
              <option key={p.min_memory_mib + '-' + p.max_memory_mib} value={i}>
                {p.min_memory_mib === p.max_memory_mib
                  ? p.min_memory_mib / 1024
                  : p.min_memory_mib / 1024 + '–' + p.max_memory_mib / 1024}
              </option>
            ))}
          </select>
        </label>
      )}
      {!choices &&
        field(
          'min_memory_mib',
          fixed ? '内存' : '最小内存',
          limits.min_memory_mib,
          limits.max_memory_mib,
          memoryStep,
          1024,
        )}
      {!choices &&
        !fixed &&
        field(
          'max_memory_mib',
          '最大内存',
          limits.min_memory_mib,
          limits.max_memory_mib,
          memoryStep,
          1024,
        )}
      <div className="sizing-review">
        <p
          id={summaryId}
          role="status"
          aria-label="计算资源摘要"
          aria-live="polite"
          aria-atomic="true"
          className={issue ? 'sizing-error' : 'sizing-summary'}
        >
          {issue ? issue.message : sizingSummary(value)}
        </p>
        <div id={helpId}>
          <p>可选边界为 {resourceRange(limits)}。</p>
          {birth && birth.maxCPUFloor > limits.min_cpu_milli && (
            <p>CPU 上限至少为 {birth.maxCPUFloor / 1000} vCPU。</p>
          )}
          {cpuLocked && <p>此实例沿用创建时的 CPU 边界。</p>}
          {memoryTargets && (
            <p>
              内存步长为 {memoryStep / 1024} GiB。可达档位为{' '}
              {memoryTargets.map((v) => v / 1024).join('、')} GiB。
            </p>
          )}
          {!modes.fixed && <p>当前边界不支持固定规格。</p>}
          {!modes.auto && <p>当前可选组合不支持自动伸缩。</p>}
          {!fixed && !issue && isFixedSize(value) && <p>上下限相同，等同于固定规格。</p>}
          {!fixed && !issue && !isFixedSize(value) && (
            <p>系统根据负载在所选范围内自动调整 CPU 或内存，上下限相同的资源保持固定。</p>
          )}
        </div>
      </div>
    </div>
  );
}
