// 审批待办的浏览器通知（审批减负批）：判定逻辑 + 通知文案 + Notification /
// Web Audio 薄封装。有 approval:decide 的用户此前只有打开审批页才轮询，
// 待办来了没有任何主动提醒；本模块供 AppShell 挂载的
// useApprovalNotifications 消费，判定函数保持纯（node 环境直测）。
//
// 浏览器 API（Notification / AudioContext）不可用或权限被拒时一律静默
// 降级——通知是增强能力，不得产生报错或打断操作。

import type { components } from '../../api/schema';

type Approval = components['schemas']['Approval'];

/** localStorage 键（与 opsmind.theme 同前缀；改名会丢用户偏好）。 */
export const APPROVAL_NOTIFY_STORAGE_KEY = 'opsmind.approvalNotify';

/**
 * 偏好按浏览器存储、不分账号（L4 保持现状）：同一浏览器多账号共用同一
 * 开关。通知能力（Notification 授权/AudioContext）本来就是浏览器级的，
 * 与账号无关；切换账号不会串到其他用户的浏览器通知。
 */

/** 默认关闭：开启需用户显式点击（同时触发 Notification 授权请求）。 */
export const DEFAULT_APPROVAL_NOTIFY_ENABLED = false;

const STORAGE_ENABLED = 'on';
const STORAGE_DISABLED = 'off';

/** 最小 Storage 形状：只用到 getItem / setItem，便于单测注入（同 themePreference）。 */
export interface NotifyPreferenceStorage {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

/** 读开关。缺失 / 非法值 / 存储被禁（隐私模式抛异常）一律回落默认（关闭）。 */
export function readNotifyEnabled(
  storage: NotifyPreferenceStorage | null | undefined,
): boolean {
  if (!storage) {
    return DEFAULT_APPROVAL_NOTIFY_ENABLED;
  }
  try {
    const raw = storage.getItem(APPROVAL_NOTIFY_STORAGE_KEY);
    if (raw === STORAGE_ENABLED) {
      return true;
    }
    if (raw === STORAGE_DISABLED) {
      return false;
    }
  } catch {
    // 隐私模式下 localStorage 读写可能直接抛 SecurityError。
  }
  return DEFAULT_APPROVAL_NOTIFY_ENABLED;
}

/** 写开关。写失败（配额/隐私模式）静默忽略：本会话状态已生效。 */
export function writeNotifyEnabled(
  storage: NotifyPreferenceStorage | null | undefined,
  enabled: boolean,
): void {
  if (!storage) {
    return;
  }
  try {
    storage.setItem(APPROVAL_NOTIFY_STORAGE_KEY, enabled ? STORAGE_ENABLED : STORAGE_DISABLED);
  } catch {
    // 忽略：持久化失败不影响当前会话的开关状态。
  }
}

/**
 * 是否应该为「新待审批到达」发通知。
 *
 * 判定输入是轮询（`GET /api/approvals?status=pending&limit=1`，列表按申请
 * 时间倒序）先后两次取到的最新一条 id。基线用 `undefined` 表示「尚未
 * 采样」（查询未返回过）、`null` 表示「已采样且队列为空」（M1：旧实现
 * 两种情况混用 null，队列从空到第一条待办时基线仍是 null、被当成首次
 * 采样而不通知——这是最常见的场景）：
 * - 上次为 undefined（尚未采样）：不通知——避免每次进系统都为存量待办
 *   骚扰；
 * - 本次为 null（队列空了）：不通知，基线推进为 null；
 * - id 相同：队列无变化，不通知；
 * - id 不同（含从 null 到有 id）：新待办到达（或前一条已决后队列顶上来
 *   的另一条待办）——值得提醒有审批权的用户。
 */
export function decideApprovalNotify(
  previousLatestId: string | null | undefined,
  currentLatestId: string | null,
): boolean {
  if (currentLatestId === null || previousLatestId === undefined) {
    return false;
  }
  return previousLatestId !== currentLatestId;
}

/**
 * 通知标题/正文按审批来源分口径（与审批队列页「类型」列同义）。
 *
 * L4：正文不带命令/发起人/服务器内容——浏览器通知在锁屏/共享屏幕上
 * 可见，命令与目标属敏感信息；正文只提示有待办，细节进应用后在审批页
 * 查看（参数因此只需 source）。
 */
export function approvalNotificationContent(approval: Pick<
  Approval,
  'source'
>): { title: string; body: string } {
  if (approval.source === 'terminal') {
    return { title: '有新的终端/桌面授权申请', body: '有一条新的待审批请求，打开应用查看详情' };
  }
  if (approval.source === 'policy') {
    return { title: '有新的审批门限变更申请', body: '有一条新的待审批请求，打开应用查看详情' };
  }
  return { title: '有待审批命令等待处理', body: '有一条新的待审批请求，打开应用查看详情' };
}

/** 浏览器是否支持 Notification API（node 环境单测 / 旧内核为 false）。 */
export function notificationSupported(): boolean {
  return typeof window !== 'undefined' && 'Notification' in window;
}

/**
 * 用户开启开关时请求通知授权；仅在「从未询问」时弹授权框——已拒绝的
 * 不再反复骚扰。L4：返回最终授权状态（不支持返回 null），调用方据此
 * 决定开关是否真的开启（被拒/不支持时回到关闭并一次性提示，开关必须
 * 反映实际能力，不能显示「已开启」却永远发不出通知）。
 */
export async function requestApprovalNotifyPermission(): Promise<NotificationPermission | null> {
  if (!notificationSupported()) {
    return null;
  }
  if (Notification.permission === 'default') {
    try {
      return await Notification.requestPermission();
    } catch {
      // 部分内核在无手势/嵌入式环境会拒绝：按当前（非 granted）处理。
      return Notification.permission;
    }
  }
  return Notification.permission;
}

/**
 * 发浏览器通知。授权未授予 / 不支持时返回 false（调用方据此跳过提示音，
 * 实现静默降级）。点击通知聚焦窗口并可选打开回调（跳审批页）。
 */
export function showApprovalNotification(
  title: string,
  body: string,
  onOpen?: () => void,
): boolean {
  if (!notificationSupported() || Notification.permission !== 'granted') {
    return false;
  }
  try {
    const notification = new Notification(title, { body });
    if (onOpen) {
      notification.onclick = () => {
        window.focus();
        onOpen();
      };
    }
    return true;
  } catch {
    // 构造 Notification 在部分内核（Android Chrome 后台限制等）会抛错。
    return false;
  }
}

// L4：模块级复用的 AudioContext——旧实现每次提示音都 new 一个（部分
// 内核对同页 AudioContext 数量有上限，泄漏后通知静音）。生命周期由
// useApprovalNotifications 管理：外壳卸载时 closeNotifyChimeContext()。
let chimeContext: AudioContext | null = null;

/** 复用（必要时创建）提示音 AudioContext；不可用环境返回 null。 */
function acquireNotifyChimeContext(): AudioContext | null {
  if (typeof window === 'undefined') {
    return null;
  }
  const Ctx =
    window.AudioContext ??
    (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
  if (!Ctx) {
    return null;
  }
  try {
    if (chimeContext === null || chimeContext.state === 'closed') {
      chimeContext = new Ctx();
    }
    // 自动播放策略会把闲置 context 挂起：发声前恢复一次。
    if (chimeContext.state === 'suspended') {
      void chimeContext.resume();
    }
    return chimeContext;
  } catch {
    chimeContext = null;
    return null;
  }
}

/** 关闭复用的提示音 AudioContext（外壳卸载时调用；不可用环境为空操作）。 */
export function closeNotifyChimeContext(): void {
  const ctx = chimeContext;
  chimeContext = null;
  if (ctx && ctx.state !== 'closed') {
    void ctx.close().catch(() => {
      // 已被内核回收等场景：静默忽略。
    });
  }
}

/**
 * 用 Web Audio 合成一个短提示音（约 0.25s 的 880Hz 正弦衰减）。无
 * AudioContext 的环境静默跳过；不引入任何音频资源或第三方库。
 */
export function playNotifyChime(): void {
  const ctx = acquireNotifyChimeContext();
  if (!ctx) {
    return;
  }
  try {
    const osc = ctx.createOscillator();
    const gain = ctx.createGain();
    osc.type = 'sine';
    osc.frequency.value = 880;
    gain.gain.setValueAtTime(0.08, ctx.currentTime);
    gain.gain.exponentialRampToValueAtTime(0.0001, ctx.currentTime + 0.25);
    osc.connect(gain);
    gain.connect(ctx.destination);
    osc.start();
    osc.stop(ctx.currentTime + 0.25);
    // 复用 context：不随单次播放 close（旧实现每次 new + onended close，
    // 会泄漏同页 AudioContext）。
  } catch {
    // 自动播放策略限制等：静默降级，不报错。
  }
}

/** 读取偏好存储入口（themePreference.getStorage 同款防御）。 */
export function getNotifyPreferenceStorage(): NotifyPreferenceStorage | null {
  try {
    return typeof window === 'undefined' ? null : window.localStorage;
  } catch {
    return null;
  }
}
