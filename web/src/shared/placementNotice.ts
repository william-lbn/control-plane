import type { Operation } from '../api.ts';

export function placementNotice(
  operation: Pick<Operation, 'state' | 'error_code' | 'retryable'>,
  canEdit = true,
): string | undefined {
  if (operation.state !== 'failed' || operation.error_code !== 'compute_placement_unavailable') {
    return undefined;
  }
  const reason = '暂时没有符合所选规格的可用资源。';
  return canEdit && operation.retryable
    ? reason + '请稍后重试原操作，无需重新创建。'
    : reason + '请联系项目管理员并提供操作编号。';
}
