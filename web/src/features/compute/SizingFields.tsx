import { useId, useState } from 'react';
import {
  computeRequest,
  cpuTracks,
  creationCpuStep,
  editingEqualRange,
  editSizingField,
  fixedBounds,
  isFixedSize,
  matchesBirthRange,
  memoryChoicesForMode,
  rememberedSizing,
  resourceRange,
  sizingIssue,
  sizingModes,
  sizingSummary,
  sizingTransition,
  smallerStart,
} from './sizing';
import type { BirthChoices, Bounds, ModeDrafts, computeInputHints } from './sizing';

// A preset switch remounts this editor. Keep the two modes together with
// the visible fields, but never restore a pending increase confirmation.
export type SizingEditorState = {
  fixed: boolean;
  drafts: ModeDrafts;
  manualMemory: boolean;
};

export function SizingFields({
  value,
  limits,
  memoryStep,
  memoryTargets,
  birth,
  defaults,
  inputHints,
  cpuLocked = false,
  disabled,
  initialEditor,
  onChange,
}: {
  value: Bounds;
  limits: Bounds;
  memoryStep: number;
  memoryTargets?: number[];
  birth?: BirthChoices;
  defaults?: Bounds;
  inputHints?: ReturnType<typeof computeInputHints>;
  cpuLocked?: boolean;
  disabled: boolean;
  initialEditor?: SizingEditorState;
  onChange: (bounds: Bounds, editor: SizingEditorState) => void;
}) {
  const [modeFixed, setFixed] = useState(
    initialEditor?.fixed ?? (isFixedSize(value) && !editingEqualRange(value)),
  );
  const memoryOnly = birth?.memoryOnly === true;
  const fixed =
    memoryOnly && Number.isFinite(value.min_memory_mib) && Number.isFinite(value.max_memory_mib)
      ? value.min_memory_mib === value.max_memory_mib && !editingEqualRange(value)
      : modeFixed;
  const singleCPU = fixed || memoryOnly;
  const selectable = memoryOnly && birth ? { ...limits, min_cpu_milli: birth.maxCPUFloor } : limits;
  const summaryId = useId();
  const helpId = useId();
  const description = `${summaryId} ${helpId}`;
  const choices = birth && memoryChoicesForMode(birth.ranges, fixed, limits, birth.fixedCPUOnly);
  const peers = !cpuLocked && birth ? (fixed ? inputHints?.fixed : inputHints?.auto) : undefined;
  const memoryHints =
    choices &&
    [...choices, ...(peers?.ranges ?? [])].filter(
      (p) => !memoryOnly || fixed || p.min_memory_mib < p.max_memory_mib,
    );
  const cpuStep = cpuLocked ? undefined : creationCpuStep(birth?.cpuStepMilli);
  const tracks = birth && !cpuLocked ? cpuTracks(value, limits, fixed, birth) : [];
  const modes = sizingModes(limits, cpuLocked, birth);
  const issue = sizingIssue(value, limits, memoryStep, memoryTargets, cpuLocked, birth);
  const policy = { limits, memoryStep, memoryTargets, cpuLocked, birth };
  const [drafts, setDrafts] = useState<ModeDrafts>(initialEditor?.drafts ?? {});
  const [review, setReview] = useState(false);
  const [manualMemory, setManualMemory] = useState(initialEditor?.manualMemory ?? false);
  const cpuOptions = useId();
  const lowMemoryOptions = useId();
  const highMemoryOptions = useId();
  // Derive hints from this response. Text input remains available between
  // CPU hints and the exact memory pair is checked again on submission.
  const cpuValues = [
    ...new Set(
      [
        memoryOnly ? birth?.maxCPUFloor : limits.min_cpu_milli,
        birth?.maxCPUFloor,
        defaults?.min_cpu_milli,
        defaults?.max_cpu_milli,
        limits.max_cpu_milli,
        ...(peers?.cpu ?? []),
      ].filter((v): v is number => typeof v === 'number'),
    ),
  ].sort((a, b) => a - b);
  const lowMemory = [...new Set(memoryHints?.map((p) => p.min_memory_mib))].sort((a, b) => a - b);
  const highMemory = [
    ...new Set(
      memoryHints
        ?.filter((p) => p.min_memory_mib === value.min_memory_mib)
        .map((p) => p.max_memory_mib),
    ),
  ].sort((a, b) => a - b);
  const [previous, setPrevious] = useState<Bounds>();
  const smaller = smallerStart(value, fixed, policy);
  const undo = rememberedSizing(previous, fixed, policy);
  const initial = defaults && rememberedSizing(defaults, isFixedSize(defaults), policy);
  const change = sizingTransition(value, fixed, drafts, policy);
  function edit(next: Bounds, editor = { fixed, drafts, manualMemory }) {
    setPrevious(undefined);
    setReview(false);
    onChange(next, editor);
  }
  function reduceStart() {
    if (!smaller || disabled || review) return;
    setPrevious({ ...value });
    onChange(smaller, { fixed, drafts, manualMemory });
  }
  function restoreDefault() {
    if (!initial || disabled) return;
    setDrafts({});
    setFixed(isFixedSize(initial));
    edit(initial, { fixed: isFixedSize(initial), drafts: {}, manualMemory });
  }
  function selectMode(nextFixed: boolean, confirmed = false) {
    if (disabled || nextFixed === fixed || !change) return;
    if (change.increase && !confirmed) {
      setReview(true);
      return;
    }
    setDrafts(change.drafts);
    setFixed(nextFixed);
    edit(change.value, { fixed: nextFixed, drafts: change.drafts, manualMemory });
  }
  function field(
    key: keyof Bounds,
    label: string,
    min: number,
    max: number,
    step: number | undefined,
    scale: number,
  ) {
    const cpu = scale === 1000;
    const canExplore = cpu ? peers?.cpu.some((v) => v !== min) : manualMemory && choices;
    return (
      <label>
        {label}（{cpu ? 'vCPU' : 'GiB'}）
        <input
          type="number"
          list={
            cpu
              ? cpuOptions
              : choices
                ? key === 'min_memory_mib'
                  ? lowMemoryOptions
                  : highMemoryOptions
                : undefined
          }
          inputMode="decimal"
          required
          aria-label={label}
          aria-describedby={description}
          aria-invalid={issue?.field === (cpu ? 'cpu' : 'memory')}
          min={min / scale}
          max={max / scale}
          step={step === undefined ? 'any' : step / scale}
          value={Number.isFinite(value[key]) ? value[key] / scale : ''}
          disabled={disabled}
          readOnly={(min === max && !canExplore) || (cpu && cpuLocked)}
          onChange={(event) => {
            // Preserve a typed zero as the beginning of a fractional vCPU.
            // A cleared field stays invalid until the user supplies a value.
            edit(
              editSizingField(value, key, event.currentTarget.valueAsNumber * scale, fixed, birth),
            );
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
          disabled={disabled || !change}
          onChange={(event) => selectMode(event.target.value === 'fixed')}
        >
          <option value="fixed" disabled={!modes.fixed}>
            固定规格
          </option>
          <option value="auto" disabled={!modes.auto}>
            {memoryOnly ? '自动伸缩（仅内存）' : '自动伸缩'}
          </option>
        </select>
      </label>
      {review && change?.increase && (
        <div>
          <p role="status">切换后资源上限会提高。当前设置尚未改变。</p>
          <button
            className="button"
            type="button"
            onClick={() => selectMode(!fixed, true)}
            disabled={disabled}
          >
            切换到{fixed ? '自动伸缩' : '固定规格'} · {resourceRange(change.value)}
          </button>
          <button className="button" type="button" onClick={() => setReview(false)}>
            保持当前设置
          </button>
        </div>
      )}
      <datalist id={cpuOptions}>
        {cpuValues.map((cpu) => (
          <option key={cpu} value={cpu / 1000} />
        ))}
      </datalist>
      {tracks.length > 0 && (
        <div className="sizing-review">
          {tracks.map(({ key, label, min, max, step }) => (
            <label key={key}>
              {label} · {value[key] / 1000} vCPU
              <input
                type="range"
                aria-label={label}
                aria-valuetext={value[key] / 1000 + ' vCPU'}
                aria-describedby={description}
                disabled={disabled}
                min={min}
                max={max}
                step={step}
                value={value[key]}
                onChange={(event) => {
                  edit(
                    editSizingField(value, key, event.currentTarget.valueAsNumber, fixed, birth),
                  );
                }}
              />
            </label>
          ))}
          <p>每格 {tracks[0].step / 1000} vCPU。也可以直接输入数值。</p>
        </div>
      )}
      {field(
        'min_cpu_milli',
        singleCPU ? 'CPU' : '最小 CPU',
        singleCPU && birth ? birth.maxCPUFloor : limits.min_cpu_milli,
        limits.max_cpu_milli,
        cpuStep,
        1000,
      )}
      {!singleCPU &&
        field(
          'max_cpu_milli',
          '最大 CPU',
          birth?.maxCPUFloor ?? limits.min_cpu_milli,
          limits.max_cpu_milli,
          cpuStep,
          1000,
        )}
      {choices && (
        <div className="sizing-review">
          <button
            type="button"
            className="button"
            aria-pressed={manualMemory}
            disabled={disabled}
            onClick={() => setManualMemory(!manualMemory)}
          >
            {manualMemory ? '从可用组合选择' : '手动填写内存'}
          </button>
          {manualMemory && (
            <>
              <datalist id={lowMemoryOptions}>
                {lowMemory.map((mib) => (
                  <option key={mib} value={mib / 1024} />
                ))}
              </datalist>
              <datalist id={highMemoryOptions}>
                {highMemory.map((mib) => (
                  <option key={mib} value={mib / 1024} />
                ))}
              </datalist>
              <p>
                输入 GiB。{fixed ? '建议值' : '建议起步值'}为{' '}
                {lowMemory.map((v) => v / 1024).join('、')}。
              </p>
              {!fixed && highMemory.length > 0 && (
                <p>与起步值配对的上限为 {highMemory.map((v) => v / 1024).join('、')} GiB。</p>
              )}
            </>
          )}
        </div>
      )}
      {choices && !manualMemory && (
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
              if (pair)
                edit({
                  ...computeRequest(value),
                  min_memory_mib: pair.min_memory_mib,
                  max_memory_mib: pair.max_memory_mib,
                });
            }}
          >
            {!matchesBirthRange(value, choices) && (
              <option value={-1} disabled>
                请选择可用组合
              </option>
            )}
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
      {cpuLocked && memoryTargets && limits.min_memory_mib < limits.max_memory_mib && (
        <div className="sizing-review">
          {(['min_memory_mib', 'max_memory_mib'] as const).map((key) => {
            const low = key === 'min_memory_mib';
            if (fixed && !low) return null;
            const label = fixed ? '固定内存' : low ? '内存下限' : '内存上限';
            const selected = value[key];
            if (
              !Number.isSafeInteger(selected) ||
              selected < limits.min_memory_mib ||
              selected > limits.max_memory_mib ||
              selected % memoryStep !== 0
            )
              return <p key={key}>请先按步长填写{label}。</p>;
            return (
              <label key={key}>
                {label} · {selected / 1024} GiB
                <input
                  type="range"
                  min={limits.min_memory_mib}
                  max={limits.max_memory_mib}
                  step={memoryStep}
                  value={selected}
                  aria-label={label}
                  aria-valuetext={selected / 1024 + ' GiB'}
                  aria-describedby={description}
                  disabled={disabled}
                  onChange={(event) => {
                    const result = { ...value, [key]: event.currentTarget.valueAsNumber };
                    edit(fixed ? fixedBounds(result) : result);
                  }}
                />
              </label>
            );
          })}
        </div>
      )}
      {(!choices || manualMemory) &&
        field(
          'min_memory_mib',
          fixed ? '内存' : '最小内存',
          limits.min_memory_mib,
          limits.max_memory_mib,
          memoryStep,
          1024,
        )}
      {(!choices || manualMemory) &&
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
          <p>当前规格范围为 {resourceRange(selectable)}。</p>
          {!fixed && !issue && isFixedSize(value) && (
            <p>上下限相同，当前资源将保持固定。拉开允许的上下限即可自动伸缩。</p>
          )}
          {!!peers?.cpu.length && (
            <p>也可填写同地域其他规格的 CPU 和内存。匹配后请手动切换，填写值会保留。</p>
          )}
          {memoryOnly && (
            <p>
              CPU 在创建后保持所选值。
              {fixed ? '内存也保持固定。' : '只有内存随负载在所选范围内调整。'}
            </p>
          )}
          {birth?.fixedCPUOnly && !memoryOnly && (
            <p>可在创建时自选 CPU，启动后保持所选值。内存需要匹配已验证的启动规格。</p>
          )}
          {!review && smaller && (
            <button className="button" type="button" onClick={reduceStart} disabled={disabled}>
              {fixed ? '使用较小固定规格' : '降低起步配置'} · {resourceRange(smaller)}
            </button>
          )}
          {!fixed && (smaller || undo) && <p>仅调低起步值，资源上限和预留额度保持不变。</p>}
          {!review && undo && (
            <button className="button" type="button" onClick={() => edit(undo)} disabled={disabled}>
              撤销调整 · {resourceRange(undo)}
            </button>
          )}
          {initial && (
            <button className="button" type="button" onClick={restoreDefault} disabled={disabled}>
              恢复默认值 · {resourceRange(initial)}
            </button>
          )}
          {cpuStep !== undefined && !tracks.length && <p>CPU 每次可调整 {cpuStep / 1000} vCPU。</p>}
          {birth && birth.maxCPUFloor > limits.min_cpu_milli && (
            <p>
              {memoryOnly ? 'CPU 至少为' : 'CPU 上限至少为'} {birth.maxCPUFloor / 1000} vCPU。
            </p>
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
          {!memoryOnly && !fixed && !issue && !isFixedSize(value) && (
            <p>
              {value.min_cpu_milli === value.max_cpu_milli
                ? 'CPU 保持固定，只有内存可在所选范围内调整。'
                : value.min_memory_mib === value.max_memory_mib
                  ? '内存保持固定，只有 CPU 可在所选范围内调整。'
                  : 'CPU 和内存各自使用所选范围，调整时不会超出各自的上限。'}
            </p>
          )}
        </div>
      </div>
    </div>
  );
}
