export const subscription = 'realtime:subscribe';

export function includesInference(capability: string) {
  return capability === 'ai_gateway:invoke' || capability === 'combined';
}

export function credentialFields(capability: string, models: string) {
  if (!includesInference(capability)) {
    if (!['storage:read', 'storage:write', subscription].includes(capability)) {
      throw new Error('请选择支持的凭据能力。');
    }
    return { scopes: [capability], allowed_models: [] };
  }
  return {
    scopes: capability === 'combined' ? ['ai_gateway:invoke', 'storage:write'] : [capability],
    allowed_models: models
      .split(',')
      .map((model) => model.trim())
      .filter(Boolean),
  };
}
