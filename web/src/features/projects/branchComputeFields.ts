// 数据分支不申请计算资源。保留选择计算节点时的密码和规格合同。
export function branchComputeFields<T>(createEndpoint: boolean, password: string, bounds: T) {
  if (!createEndpoint) return { create_endpoint: false };
  return { create_endpoint: true, password, autoscaling: bounds };
}
