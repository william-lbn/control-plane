import { retryAfterSeconds } from './followOperation.ts';

export class ApiError extends Error {
  status: number;
  code: string;
  requestId?: string;
  retryAfterSeconds?: number;

  constructor(
    status: number,
    code: string,
    message: string,
    requestId?: string,
    retryAfter?: number,
  ) {
    super(message);
    this.status = status;
    this.code = code;
    this.requestId = requestId;
    this.retryAfterSeconds = retryAfter;
  }
}

function objectFields(value: unknown): Record<string, unknown> | undefined {
  if (value && typeof value === 'object' && !Array.isArray(value)) {
    return value as Record<string, unknown>;
  }
}

function positive(n: unknown): n is number {
  return typeof n === 'number' && Number.isSafeInteger(n) && n > 0;
}

function range(low: number, high: number, divisor: number) {
  return low === high ? String(low / divisor) : [low / divisor, high / divisor].join('–');
}

function offeredRanges(hint: Record<string, unknown>) {
  const limits = objectFields(hint.bounds);
  if (!limits) return '';
  const {
    min_cpu_milli: cpu,
    max_cpu_milli: maxCPU,
    min_memory_mib: memory,
    max_memory_mib: maxMemory,
  } = limits;
  const floor = hint.min_selectable_max_cpu_milli;
  const slot = hint.memory_slot_mib;
  const step = hint.cpu_step_milli;
  if (
    !positive(cpu) ||
    !positive(maxCPU) ||
    !positive(floor) ||
    cpu > floor ||
    floor > maxCPU ||
    (step !== undefined &&
      (!positive(step) || cpu % step !== 0 || floor % step !== 0 || maxCPU % step !== 0)) ||
    !positive(memory) ||
    !positive(maxMemory) ||
    memory > maxMemory ||
    !positive(slot) ||
    memory % slot !== 0 ||
    maxMemory % slot !== 0
  )
    return '';
  const cpuRange = range(cpu, maxCPU, 1000);
  const ramRange = range(memory, maxMemory, 1024);
  const limitsText =
    `当前范围为 ${cpuRange} vCPU / ${ramRange} GiB。` +
    (positive(step) ? `CPU 步长为 ${step / 1000} vCPU。` : '') +
    `CPU 上限至少为 ${floor / 1000} vCPU，内存步长为 ${slot} MiB。`;
  const pairs = hint.memory_birth_ranges;
  if (!Array.isArray(pairs)) return limitsText;
  if (!pairs.length) return limitsText + '此规格当前没有可选内存组合。';
  const choices: string[] = [];
  for (const pair of pairs) {
    const row = objectFields(pair);
    const low = row?.min_memory_mib;
    const high = row?.max_memory_mib;
    if (
      !positive(low) ||
      !positive(high) ||
      low < memory ||
      high > maxMemory ||
      low > high ||
      low % slot !== 0 ||
      high % slot !== 0
    )
      return limitsText;
    choices.push(range(low, high, 1024));
  }
  const examples = choices.slice(0, 3).join('、');
  const more = choices.length > 3 ? ` 等 ${choices.length} 组` : '';
  return `${limitsText}可选内存组合有 ${examples} GiB${more}。`;
}

// Use only the public reason and validated numbers. Never display a rejected request body.
export function sizingRejection(status: number, data: Record<string, unknown> | null) {
  if (status !== 422 || data?.code !== 'invalid_dsga_bounds') return;
  const hint = objectFields(data.sizing);
  let reason = '当前计算资源配置不可用。';
  if (hint?.reason === 'cpu_bounds') reason = 'CPU 范围不符合当前规格要求。';
  if (hint?.reason === 'memory_bounds') reason = '内存范围或步长不符合当前规格要求。';
  if (hint?.reason === 'memory_pair') reason = '当前规格不支持所选的内存上下限组合。';
  return reason + (hint ? offeredRanges(hint) : '') + '请重新获取可用规格，确认后再提交。';
}

// Never return a success-shaped empty object for a truncated/HTML response.
// Only the accepted-Operation observer retries reads; this parser does not
// repeat a request, and callers must retain mutation idempotency on uncertainty.
export async function decodeAPIResponse<T>(response: Response): Promise<T> {
  // HTTP 204 has no representation. Keep rejecting missing/truncated JSON for
  // ordinary 2xx responses; an explicitly empty DELETE receipt is valid.
  if (response.status === 204) return undefined as T;
  let value: unknown;
  try {
    value = await response.json();
  } catch {
    if (response.ok)
      throw new ApiError(502, 'invalid_api_response', '服务响应不完整，请继续查询已受理的操作。');
    throw new ApiError(
      response.status,
      'request_failed',
      `HTTP ${response.status}`,
      undefined,
      retryAfterSeconds(response.headers.get('Retry-After')),
    );
  }
  const data =
    value && typeof value === 'object' && !Array.isArray(value)
      ? (value as Record<string, unknown>)
      : null;
  if (!response.ok)
    throw new ApiError(
      response.status,
      typeof data?.code === 'string' ? data.code : 'request_failed',
      sizingRejection(response.status, data) ??
        (typeof data?.message === 'string' ? data.message : `HTTP ${response.status}`),
      typeof data?.request_id === 'string' ? data.request_id : undefined,
      retryAfterSeconds(response.headers.get('Retry-After')),
    );
  if (!data)
    throw new ApiError(502, 'invalid_api_response', '服务响应格式不正确，请继续查询已受理的操作。');
  return data as T;
}
