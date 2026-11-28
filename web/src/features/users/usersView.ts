// 用户管理页的纯逻辑（护栏 + 状态文案）。
//
// 服务端在事务内做最后管理员/自我操作守卫（CONTRACT.md 12.3 第 14/15 条，
// 409 LAST_ADMIN / SELF_OPERATION）。前端提前禁用按钮并说明原因只是
// 「别让用户点了才报错」，不是授权：并发窗口下的最终判定仍在服务端。

import type { components } from '../../api/schema';
import { ROLE_DESCRIPTIONS, type Role } from '../../lib/rbacPermissions';

export type User = components['schemas']['User'];

export interface GuardResult {
  allowed: boolean;
  /** 不允许时的中文原因（按钮 Tooltip / 确认框）。 */
  reason?: string;
}

const ALLOW: GuardResult = { allowed: true };

export function enabledAdminCount(users: readonly User[]): number {
  return users.filter((user) => user.role === 'admin' && user.enabled).length;
}

/**
 * 启用的可审批账号（管理员 + 审批者）数量：审批降级判定口径。
 *
 * 服务器的 single_admin_degraded（GET /api/settings、/api/auth/me）按同一
 * 口径计算——启用的管理员加审批者不超过 1 个时，没有人能批准任何请求。
 */
export function enabledApproverCount(users: readonly User[]): number {
  return users.filter(
    (user) => (user.role === 'admin' || user.role === 'approver') && user.enabled,
  ).length;
}

/** 审批降级：可审批账号（管理员 + 审批者）合计不超过 1 个。 */
export function isSingleApproverDegraded(users: readonly User[]): boolean {
  return enabledApproverCount(users) <= 1;
}

/** 该用户是否是当前唯一启用中的管理员。 */
export function isLastEnabledAdmin(user: User, users: readonly User[]): boolean {
  return user.role === 'admin' && user.enabled && enabledAdminCount(users) <= 1;
}

/**
 * 修改邮箱护栏（契约 12.8）：admin/approver 的登记邮箱是密码重置通道，
 * 服务端冻结不可改（403 EMAIL_IMMUTABLE）；需要换邮箱只能停用后重建。
 */
export function canChangeEmail(user: User): GuardResult {
  if (user.role === 'admin' || user.role === 'approver') {
    return {
      allowed: false,
      reason: '管理员与审批者账号的邮箱不可修改，如需更换请停用后重新创建',
    };
  }
  return ALLOW;
}

/**
 * 邮箱弹窗的提交守卫（审批减负批）：提交与现邮箱相同的值是空操作——
 * 后端只对「实际变化」吊销会话（internal/httpapi/users_handlers.go
 * emailChanged 判定），弹窗却会显示「会话已被吊销、审批已作废」的误导
 * 反馈。弹窗预填了现邮箱，直接点保存很容易触发。与 canSubmitRoleChange
 * 的「角色未变化」守卫同构；比较两侧都去首尾空白（提交时也会 trim）。
 */
export function canSubmitEmailChange(user: User, nextEmail: string): GuardResult {
  if (nextEmail.trim() === user.email.trim()) {
    return { allowed: false, reason: '邮箱未变化' };
  }
  return canChangeEmail(user);
}

export function canDisableUser(
  user: User,
  currentUserId: string,
  users: readonly User[],
): GuardResult {
  if (!user.enabled) {
    return { allowed: false, reason: '账号已停用' };
  }
  if (user.id === currentUserId) {
    return { allowed: false, reason: '不能停用自己' };
  }
  if (isLastEnabledAdmin(user, users)) {
    return { allowed: false, reason: '不能停用最后一个管理员' };
  }
  return ALLOW;
}

/**
 * 账号是否仍在邀请流程中（含邀请已过期）。
 *
 * 这类账号没有可用密码：启用会得到一个无法登录的账号，重置密码也不会把
 * enabled 置 true，还会让邮箱里的邀请链接失效。唯一可用的操作是重发邀请。
 */
export function isInvitePending(user: User): boolean {
  return !user.enabled && user.invite_pending;
}

/** 启用停用账号总是允许的；待接受邀请（含过期）只能重发邀请。 */
export function canEnableUser(user: User): GuardResult {
  if (user.enabled) {
    return { allowed: false, reason: '账号已启用' };
  }
  if (isInvitePending(user)) {
    return { allowed: false, reason: '账号待接受邀请（或邀请已过期），请重发邀请' };
  }
  return ALLOW;
}

/** 重发邀请只对「停用 + 仍持有未使用 invite」的账号开放。 */
export function canResendInvite(user: User): GuardResult {
  if (!isInvitePending(user)) {
    return { allowed: false, reason: '账号不在邀请流程中' };
  }
  return ALLOW;
}

export function canChangeRole(
  user: User,
  currentUserId: string,
  users: readonly User[],
): GuardResult {
  if (user.id === currentUserId) {
    return { allowed: false, reason: '不能修改自己的角色' };
  }
  if (isLastEnabledAdmin(user, users)) {
    return { allowed: false, reason: '不能降级最后一个管理员' };
  }
  return ALLOW;
}

/** 角色弹窗的提交守卫：目标角色与原角色相同不提交。 */
export function canSubmitRoleChange(
  user: User,
  nextRole: User['role'],
  currentUserId: string,
  users: readonly User[],
): GuardResult {
  if (nextRole === user.role) {
    return { allowed: false, reason: '角色未变化' };
  }
  return canChangeRole(user, currentUserId, users);
}

export function canResetPassword(user: User, currentUserId: string): GuardResult {
  if (user.id === currentUserId) {
    return { allowed: false, reason: '不能重置自己的密码' };
  }
  if (isInvitePending(user)) {
    // 服务端同样拒绝：reset 只改密码不置 enabled，接受后仍无法登录，且会
    // 让未使用的邀请链接失效（第 5 轮走查 medium）。
    return { allowed: false, reason: '账号待接受邀请（或邀请已过期），请先重发邀请' };
  }
  return ALLOW;
}

export function canRevokeSessions(user: User, currentUserId: string): GuardResult {
  if (user.id === currentUserId) {
    return { allowed: false, reason: '不能吊销自己的会话（请退出登录）' };
  }
  return ALLOW;
}

export interface UserStatusMeta {
  label: string;
  color: string;
}

export function userStatus(user: User): UserStatusMeta {
  if (user.enabled) {
    return { label: '已启用', color: 'green' };
  }
  if (user.invite_pending) {
    return { label: '待接受邀请', color: 'gold' };
  }
  return { label: '已停用', color: 'default' };
}

/**
 * 页面顶部「权限护栏」提示文案（L5）：降级提示不再在这里出现——降级时
 * 页面另有醒目的 warning Alert（带「创建用户」出路按钮），两处同屏
 * 会把同一句话显示两遍；本函数只负责数量口径与自我操作/会话吊销说明。
 */
export function adminGuardHint(users: readonly User[], currentUserId: string): string {
  const approvers = enabledApproverCount(users);
  const self = users.find((user) => user.id === currentUserId);
  const selfNote = self ? '不能停用自己或修改自己的角色。' : '';
  return `当前有 ${approvers} 个启用的可审批账号（管理员 + 审批者）；${selfNote}停用、改角色、修改邮箱与重置密码会立即吊销目标账号的会话。`;
}

/**
 * 重置密码按钮对无邮箱账号的 Tooltip：说明原因并给出出路。
 *
 * operator/auditor 可以先「修改邮箱」补全再重试，或走主机侧离线重置；
 * admin/approver 邮箱冻结（契约 12.8）只有离线重置一条出路——旧实现把
 * 以「或」开头的同一句离线说明原样拼上，出现悬空的「；或」。
 */
export function resetEmailMissingHint(user: User): string {
  const offline = `可在主机上运行 aiops admin reset --user ${user.username} --reason <原因> --confirm（会生成新密码并只打印一次）`;
  if (canChangeEmail(user).allowed) {
    return `该账号未配置邮箱，无法投递重置链接；可先在「修改邮箱」补全后重试，或${offline}`;
  }
  return `该账号未配置邮箱，无法投递重置链接；${offline}`;
}

/**
 * 重置密码遇 503 DELIVERY_UNAVAILABLE 的场景化文案（describeFailure 的
 * 用户页特化）：通用指引之外，重置场景给出主机侧 aiops admin reset。
 */
export function resetDeliveryHint(username: string): string {
  return `通知通道不可用，重置链接无法投递：可在服务端配置 SMTP 后重试；或在主机上运行 aiops admin reset --user ${username} --reason <原因> --confirm（会生成新密码并只打印一次，请立即转交对方）`;
}

/**
 * roleDescription 返回角色职责说明（与 ROLE_DESCRIPTIONS 同源）。
 *
 * 改角色弹窗与创建用户弹窗必须显示同一段说明：只列四个角色名会让管理员
 * 不知道「审批者不能发起对话」「审计员只读」（评审 medium）。
 */
export function roleDescription(role: string | null | undefined): string {
  if (!role) {
    return '';
  }
  return ROLE_DESCRIPTIONS[role as Role] ?? '';
}
