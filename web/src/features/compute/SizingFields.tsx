import { useState } from 'react';
import { fixedBounds } from './sizing';
import type { Bounds } from './sizing';

export function SizingFields({
  value,
  limits,
  memoryStep,
  memoryTargets,
  cpuLocked = false,
  disabled,
  onChange,
}: {
  value: Bounds;
  limits: Bounds;
  memoryStep: number;
  memoryTargets?: number[];
  cpuLocked?: boolean;
  disabled: boolean;
  onChange: (bounds: Bounds) => void;
}) {
  const [fixed, setFixed] = useState(
    value.min_cpu_milli === value.max_cpu_milli && value.min_memory_mib === value.max_memory_mib,
  );
  const canFix = !cpuLocked || limits.min_cpu_milli === limits.max_cpu_milli;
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
          onChange={(event) => {
            const nextFixed = event.target.value === 'fixed';
            setFixed(nextFixed);
            onChange(
              nextFixed
                ? fixedBounds(value)
                : {
                    ...value,
                    max_cpu_milli: limits.max_cpu_milli,
                    max_memory_mib: limits.max_memory_mib,
                  },
            );
          }}
        >
          <option value="fixed" disabled={!canFix}>
            固定规格
          </option>
          <option value="auto" disabled={!rangeAvailable}>
            自动伸缩
          </option>
        </select>
      </label>
      {field(
        'min_cpu_milli',
        fixed ? 'CPU' : '最小 CPU',
        limits.min_cpu_milli,
        limits.max_cpu_milli,
        250,
        1000,
      )}
      {!fixed &&
        field('max_cpu_milli', '最大 CPU', limits.min_cpu_milli, limits.max_cpu_milli, 250, 1000)}
      {field(
        'min_memory_mib',
        fixed ? '内存' : '最小内存',
        limits.min_memory_mib,
        limits.max_memory_mib,
        memoryStep,
        1024,
      )}
      {!fixed &&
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
