import type { Endpoint } from '../../api';

// This is a recovery hint from the current endpoint, never an authorization
// decision. A failed capability read must not hide a pending operation.
export function recoveryNotice(
  target: Pick<Endpoint, 'state' | 'observed_state' | 'lifecycle_capability'> | undefined,
  pending: boolean,
  readOnly: boolean,
) {
  const mode = target?.lifecycle_capability?.resume_mode;
  const suspended = target?.state === 'suspended';
  const blockNewResume = !pending && suspended && mode === 'unavailable';
  if (pending || !target || (!suspended && target.state !== 'active'))
    return { blockNewResume, text: '' };
  if (target.observed_state !== target.state)
    return { blockNewResume, text: '计算状态仍在更新，请等待状态确认后再操作。' };
  if (readOnly || mode === 'unavailable')
    return {
      blockNewResume,
      text: '当前无法从此处唤醒。请让项目管理员确认权限和可用的恢复方式。',
    };
  if (mode !== 'explicit')
    return {
      blockNewResume,
      text: '尚未确认此实例的唤醒方式。请先查看计算状态，连接请求可能无法自动唤醒。',
    };
  return {
    blockNewResume,
    text: suspended
      ? '此实例已暂停。请选择“唤醒 Compute”，等操作成功后再连接。'
      : '此实例暂停后需要在计算页手动唤醒，直接连接不会启动实例。',
  };
}
