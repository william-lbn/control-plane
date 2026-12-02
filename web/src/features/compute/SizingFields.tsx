import { useState } from 'react';
import { fixedBounds, matchesBirthRange, memoryChoicesForMode } from './sizing';
import type { MemoryBirthRange } from '../../api';
import type { Bounds } from './sizing';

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
  birth?: { ranges: MemoryBirthRange[]; maxCPUFloor: number };
  cpuLocked?: boolean;
  disabled: boolean;
  onChange: (bounds: Bounds) => void;
}) {
  const [fixed, setFixed] = useState(
    value.min_cpu_milli === value.max_cpu_milli && value.min_memory_mib === value.max_memory_mib,
  );
  const choices = birth && memoryChoicesForMode(birth.ranges, fixed, limits);
  const canFix =
    (!cpuLocked || limits.min_cpu_milli === limits.max_cpu_milli) &&
    (!birth || memoryChoicesForMode(birth.ranges, true, limits).length > 0);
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
  const rangeAvailable =
    limits.min_cpu_milli !== limits.max_cpu_milli ||
    limits.min_memory_mib !== limits.max_memory_mib;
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
          value={fixed ? 'fixed' : 'auto'}
          disabled={disabled}
          onChange={(event) => selectMode(event.target.value === 'fixed')}
        >
          <option value="fixed" disabled={!canFix}>
            固定规格
          </option>
          <option
            value="auto"
            disabled={
              !rangeAvailable ||
              (birth && !memoryChoicesForMode(birth.ranges, false, limits).length)
            }
          >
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
      <p className="subtle-note">
        CPU {limits.min_cpu_milli / 1000}–{limits.max_cpu_milli / 1000} vCPU。
        {memoryTargets
          ? `可达内存档位 ${memoryTargets.map((v) => v / 1024).join('、')} GiB。`
          : `内存 ${limits.min_memory_mib / 1024}–${limits.max_memory_mib / 1024} GiB。`}
        {cpuLocked && '此实例沿用创建时的 CPU 边界。'}
      </p>
    </div>
  );
}
