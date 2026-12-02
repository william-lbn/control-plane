import type { BranchComputeMode } from '../../api';

export function branchComputeFields<T>(
  mode: BranchComputeMode | undefined,
  includeWriter: boolean,
  password: string,
  bounds: T,
) {
  if (mode !== 'inline_optional' || !includeWriter) return { create_endpoint: false };
  return { create_endpoint: true, password, autoscaling: bounds };
}
