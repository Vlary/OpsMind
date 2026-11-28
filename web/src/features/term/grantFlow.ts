// 00017：终端/RDP 授权（term|rdp 同构）的前端流程辅助。
//
// 授权模型（后端已从「单次消费、30 分钟内有效」改为「批准后长期有效，
// 直到管理员撤销」）：申请（必填理由）→ 他人批准 → 长期有效。TermPage 与
// RdpPage 的申请/恢复/轮询/文案逻辑完全同构，纯函数与常量集中在这里供
// 两页与单测共用（与 format.ts / sessionList.ts 的抽取方式一致）。

import { api } from '../../api/client';
import {
  ApiRequestError,
  toApiFailure,
  writeHeaders,
  type ApiFailure,
} from '../../components/admin/apiError';

export type GrantKind = 'term' | 'rdp';

/** 申请理由长度（契约：去掉首尾空白后 1–500 字符，按 rune 计数）。 */
export const GRANT_REASON_MAX = 500;

/**
 * 申请审批状态的轮询节奏（走查 medium）：前 5 分钟 5s 一次（与 30 分钟审批
 * 窗口内最常见的「马上处理」场景匹配），之后降到 20s 一次，直至该审批的
 * expires_at（+30s 宽限，容忍两端时钟偏差）到点才停——审批窗口结束后该行
 * 必然已终态（服务端判过期），继续轮询没有意义。
 */
export const GRANT_POLL_INTERVAL_MS = 5000;
export const GRANT_POLL_SLOW_INTERVAL_MS = 20_000;
export const GRANT_POLL_WINDOW_MS = 5 * 60_000;
const GRANT_POLL_EXPIRY_GRACE_MS = 30_000;

/**
 * 下一次轮询间隔（TanStack Query refetchInterval 回调用的纯函数）。
 *
 * 终态（approved/denied/expired）停止；pending 时：前 GRANT_POLL_WINDOW_MS
 * 内按 5s，之后按 20s；deadlineFromStartMs 是该审批 expires_at 相对本轮
 * 轮询起点的毫秒数（数据未到时传 null，按 20s 继续），到点（+宽限）停止。
 * elapsedMs 由调用方用 Date.now() - 轮询开始时刻计算。
 */
export function grantRefetchIntervalMs(
  status: string | undefined,
  elapsedMs: number,
  deadlineFromStartMs: number | null,
): number | false {
  if (status !== undefined && status !== 'pending') {
    return false;
  }
  if (elapsedMs < GRANT_POLL_WINDOW_MS) {
    return GRANT_POLL_INTERVAL_MS;
  }
  if (deadlineFromStartMs === null || elapsedMs < deadlineFromStartMs + GRANT_POLL_EXPIRY_GRACE_MS) {
    return GRANT_POLL_SLOW_INTERVAL_MS;
  }
  return false;
}

// 申请恢复锚点（走查 medium）：提交成功后把审批 id + 发起人 userId 存
// sessionStorage，刷新页面后经 GET /api/approvals/{id} 恢复「等待审批/
// 已批准/已拒绝/已过期」状态。无审批列表权限的运维工程师仍可按 id 读
// 自己发起的那条（契约 12.3）。存 userId 是因为同一标签页可能换人登录
// ——上一人的「审批中/已批准」不能展示给后来者（读取与恢复双向校验）。
const STORAGE_KEYS: Record<GrantKind, string> = {
  term: 'opsmind.term.grant.approval_id',
  rdp: 'opsmind.rdp.grant.approval_id',
};

interface StoredGrantAnchor {
  approvalId: string;
  userId: string;
}

/**
 * 读回申请锚点。锚点里的 userId 与当前用户不符（同标签页换人登录）时
 * 清除并返回 null；currentUserId 为空串（me 尚未加载，罕见）时先不判定
 * 也不清除，交由调用方对读回审批的归属校验兜底。
 */
export function readStoredGrantApprovalId(kind: GrantKind, currentUserId: string): string | null {
  try {
    const raw = window.sessionStorage.getItem(STORAGE_KEYS[kind]);
    if (raw === null || currentUserId === '') {
      return null;
    }
    const anchor = JSON.parse(raw) as Partial<StoredGrantAnchor> | null;
    if (
      typeof anchor?.approvalId === 'string' &&
      anchor.approvalId !== '' &&
      typeof anchor.userId === 'string' &&
      anchor.userId === currentUserId
    ) {
      return anchor.approvalId;
    }
    window.sessionStorage.removeItem(STORAGE_KEYS[kind]);
    return null;
  } catch {
    // storage 不可用（隐身模式等）：恢复降级为「本页会话内可见」。
    return null;
  }
}

export function storeGrantApprovalId(
  kind: GrantKind,
  approvalId: string,
  userId: string,
): void {
  try {
    const anchor: StoredGrantAnchor = { approvalId, userId };
    window.sessionStorage.setItem(STORAGE_KEYS[kind], JSON.stringify(anchor));
  } catch {
    // 同上。
  }
}

export function clearStoredGrantApprovalId(kind: GrantKind): void {
  try {
    window.sessionStorage.removeItem(STORAGE_KEYS[kind]);
  } catch {
    // 同上。
  }
}

/** 登出时清除全部类型的申请锚点（AppShell handleLogout 调用；sessionStorage 不随登出自清）。 */
export function clearStoredGrantAnchors(): void {
  for (const key of Object.values(STORAGE_KEYS)) {
    try {
      window.sessionStorage.removeItem(key);
    } catch {
      // 同上。
    }
  }
}

/** 锚点恢复回来的审批是否属于当前用户（读回后二次校验，双保险）。 */
export function isGrantAnchorOwner(
  approval: { requested_by?: string | null },
  currentUserId: string,
): boolean {
  return currentUserId !== '' && approval.requested_by === currentUserId;
}

/**
 * 会话 409 冲突体里的占用者显示名（details.holder_display_name；可能缺省）。
 */
export function sessionHolderDisplayName(failure: ApiFailure): string | null {
  const holder = failure.details?.['holder_display_name'];
  return typeof holder === 'string' && holder.trim() !== '' ? holder.trim() : null;
}

/**
 * 会话被占用的场景化文案：错误体带占用者显示名时点名（用户据此区分
 * 是自己残留的会话还是他人的会话）；不带时返回 null，由调用方沿用各自
 * 页面原有的收尾时序文案。
 */
export function describeSessionConflict(kind: GrantKind, failure: ApiFailure): string | null {
  const exists = kind === 'term' ? 'TERM_SESSION_EXISTS' : 'RDP_SESSION_EXISTS';
  if (failure.code !== exists) {
    return null;
  }
  const holder = sessionHolderDisplayName(failure);
  return holder === null
    ? null
    : `该服务器上的会话正由 ${holder} 使用；同一服务器同时只允许一个活动会话，如是您自己残留的会话请稍候其收尾，否则请先与对方协调。`;
}

/**
 * 同一用户对同一服务器重复申请授权的 409（POST …/grants）文案。
 * 期望用户在填表前就吃到已有授权的提示，这里是竞态兜底；后端 message
 * 只重申「已有授权」，中文口径已完整表达，不拼英文 detail。
 */
export function describeGrantAlreadyHeld(kind: GrantKind): string {
  const label = kind === 'term' ? '终端' : '远程桌面';
  return `你已有该服务器的${label}授权，可直接打开会话`;
}

/**
 * 授权列表（GET …/grants 返回 Approval 行）里是否已有该服务器的**本人**
 * 有效授权（走查 high：管理员视图返回全部用户的授权，必须按 requested_by
 * 归属过滤，否则管理员被误判「已有授权」而无法申请）。
 */
export function hasGrantForServer(
  grants: ReadonlyArray<{
    requested_by?: string | null;
    server_id?: string | null;
    revoked_at?: string | null;
  }>,
  serverId: string | null,
  currentUserId: string,
): boolean {
  return (
    serverId !== null &&
    currentUserId !== '' &&
    grants.some(
      (grant) =>
        grant.server_id === serverId &&
        !grant.revoked_at &&
        grant.requested_by === currentUserId,
    )
  );
}

/** 管理员授权视图的类型列中文标签。 */
export function grantKindLabel(kind: string | null | undefined): string {
  return kind === 'rdp' ? '远程桌面' : '终端';
}

/**
 * 按码点计数（建议走查）：后端与表单校验按字符（rune）计，Emoji 的
 * UTF-16 代理对应显示为 1 个字符——给 Input 的 count.strategy 传入本
 * 函数，字数显示与校验、后端口径一致。
 */
export function countReasonChars(value: string): number {
  return Array.from(value).length;
}

type GrantApiClient = Pick<typeof api, 'DELETE'>;

/**
 * 撤销一条授权（管理员，契约 8.x：DELETE /api/term|rdp/grants/{id}，
 * 撤销即时断开该授权建立的活动会话）。
 *
 * 路径模板必须带 {id}：openapi-fetch 只替换模板里真实存在的占位符，
 * 写在不带 {id} 的 /api/term/grants 上时 params.path.id 会被静默丢弃，
 * 实际请求变成 DELETE /api/term/grants（后端无此路由，404 非 JSON），
 * 撤销整体失效——grantRevokeRequest.test.ts 用 middleware 截获请求 URL。
 * client 参数仅测试注入（node 环境下生产 client 的相对 baseUrl 无法构造
 * Request），生产调用方一律省略。
 */
export async function revokeGrant(
  kind: GrantKind,
  approvalId: string,
  client: GrantApiClient = api,
): Promise<void> {
  const { error, response } = await client.DELETE(
    kind === 'rdp' ? '/api/rdp/grants/{id}' : '/api/term/grants/{id}',
    { params: { path: { id: approvalId }, header: writeHeaders() } },
  );
  if (error) {
    throw new ApiRequestError(toApiFailure(error, response));
  }
}
