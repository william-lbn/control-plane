import type { Endpoint, Operation } from '../../api';
import { followOperation } from '../../shared/followOperation.ts';

type Action = 'suspend' | 'resume';
type Target = Pick<Endpoint, 'workload_kind' | 'state' | 'observed_state'>;

export type ComputeLifecycleIntent = {
  projectId: string;
  endpointId: string;
  action: Action;
  version: number;
  key: string;
  operationId?: string;
};

export function availableLifecycleAction(endpoint: Target | undefined): Action | undefined {
  if (!endpoint || endpoint.workload_kind !== 'neonvm') return;
  if (endpoint.state === 'active' && endpoint.observed_state === 'active') return 'suspend';
  if (endpoint.state === 'suspended' && endpoint.observed_state === 'suspended') return 'resume';
}

function boundOperation(reply: unknown, intent: ComputeLifecycleIntent): Operation {
  const value =
    reply && typeof reply === 'object' && 'operation' in reply ? reply.operation : reply;
  const operation = value as (Operation & { project_id?: string; resource_type?: string }) | null;
  const actions =
    intent.action === 'resume'
      ? ['resume_endpoint_dsga_v1']
      : ['suspend_endpoint_dsga_v1', 'suspend_endpoint'];
  if (
    !operation ||
    typeof operation.id !== 'string' ||
    !operation.id ||
    (intent.operationId && operation.id !== intent.operationId) ||
    operation.project_id !== intent.projectId ||
    operation.resource_type !== 'endpoint' ||
    operation.resource_id !== intent.endpointId ||
    !actions.includes(operation.action)
  )
    throw new Error('服务返回的操作与原 Compute 请求不一致，请查看操作记录。');
  return operation;
}

export async function runComputeLifecycle({
  intent,
  submit,
  read,
  signal,
  onValue,
}: {
  intent: ComputeLifecycleIntent;
  submit: (headers: Record<string, string>, signal: AbortSignal) => Promise<unknown>;
  read: (id: string, signal: AbortSignal) => Promise<unknown>;
  signal: AbortSignal;
  onValue: (operation: Operation) => void;
}): Promise<Operation | null> {
  signal.throwIfAborted();
  if (!intent.operationId) {
    const accepted = await submit(
      { 'Idempotency-Key': intent.key, 'If-Match': `"${intent.version}"` },
      AbortSignal.any([signal, AbortSignal.timeout(10_000)]),
    );
    intent.operationId = boundOperation(accepted, intent).id;
  }
  const id = intent.operationId;
  return followOperation({
    id,
    read: async (request) => boundOperation(await read(id, request), intent),
    signal,
    onValue,
  });
}
