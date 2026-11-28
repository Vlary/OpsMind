// 审批待办的浏览器通知 hook（审批减负批）：AppShell 外壳层挂载，让有
// approval:decide 的用户不在审批页时也能发现新的待审批。
//
// 流量与协调：
// - 只取最新一条（`GET /api/approvals?status=pending&limit=1`，列表按申请
//   时间倒序）——判定只需要「最新 id 是否变化」，不拉整队；
// - 不在审批页（active=false）时停用：审批页 ApprovalsPage 已有 10s/15s
//   轮询，同一 queryKey 前缀的请求不重复发；
// - 间隔 15s（TanStack Query refetchInterval）。
//
// 开关持久化在 localStorage（opsmind.approvalNotify，默认关，按浏览器
// 存储不分账号）；浏览器不支持 Notification 或用户拒绝授权时开关回到
// 关闭并给一次性提示——开关状态反映实际通知能力（approvalNotify.ts）。

import { useQuery } from '@tanstack/react-query';
import { useCallback, useEffect, useRef, useState } from 'react';
import { useNavigate } from 'react-router-dom';

import { api } from '../../api/client';
import { qk } from '../../api/queryKeys';
import type { components } from '../../api/schema';
import { ApiRequestError, toApiFailure } from '../../components/admin/apiError';
import { message } from '../../components/antdMessage';
import { hasAnyPermission, PERMS } from '../../lib/rbacPermissions';
import { usePermissions } from '../auth/useMe';
import {
  approvalNotificationContent,
  closeNotifyChimeContext,
  decideApprovalNotify,
  getNotifyPreferenceStorage,
  playNotifyChime,
  readNotifyEnabled,
  requestApprovalNotifyPermission,
  showApprovalNotification,
  writeNotifyEnabled,
} from './approvalNotify';

type Approval = components['schemas']['Approval'];

/** 轮询间隔（审批页外轻量探测，避免与审批页高频轮询叠加）。 */
const NOTIFY_POLL_INTERVAL_MS = 15_000;

export interface ApprovalNotificationsController {
  /** 通知开关当前值（localStorage 持久化，默认关）。 */
  notifyEnabled: boolean;
  /** 切换开关：需在用户手势里调用（开启时顺带请求通知授权）。 */
  toggleNotify: () => void;
}

export function useApprovalNotifications(input: { active: boolean }): ApprovalNotificationsController {
  const navigate = useNavigate();
  const permissions = usePermissions();
  const canDecide = hasAnyPermission(permissions, [PERMS.approvalsDecide]);
  const [notifyEnabled, setNotifyEnabled] = useState(() =>
    readNotifyEnabled(getNotifyPreferenceStorage()),
  );
  // 上次轮询见到的最新 pending id（判定「新待办」的基线）。M1：undefined
  // 表示「尚未采样」（查询未返回过，不通知）、null 表示「已采样且队列为
  // 空」——旧实现两种情况混用 null，队列从空到第一条待办时被当成首次
  // 采样而漏通知（最常见的场景）。只在拿到数据时推进，见下方 effect。
  const latestIdRef = useRef<string | null | undefined>(undefined);

  const latestQuery = useQuery({
    queryKey: qk.pendingApprovals({ status: 'pending', limit: 1 }),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/approvals', {
        params: { query: { status: 'pending', limit: 1 } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items[0] ?? null;
    },
    // 三重门：开关开启 + 有审批权 + 不在审批页（避免与页内轮询重复请求）。
    enabled: notifyEnabled && canDecide && input.active,
    refetchInterval: NOTIFY_POLL_INTERVAL_MS,
  });

  // data 为 undefined = 尚未采样（查询未返回）；null = 已采样且队列空。
  const sampled = latestQuery.data !== undefined;
  const latest: Approval | null = latestQuery.data ?? null;
  useEffect(() => {
    if (!sampled) {
      return;
    }
    const previousId = latestIdRef.current;
    const latestId = latest?.id ?? null;
    latestIdRef.current = latestId;
    if (!decideApprovalNotify(previousId, latestId) || !latest) {
      return;
    }
    const content = approvalNotificationContent(latest);
    // 提示音只在通知真实发出时响：权限被拒/浏览器不支持时静默降级。
    if (showApprovalNotification(content.title, content.body, () => navigate('/approvals'))) {
      playNotifyChime();
    }
  }, [sampled, latest, navigate]);

  // 外壳卸载时释放复用的提示音 AudioContext（approvalNotify 模块级单例）。
  useEffect(() => closeNotifyChimeContext, []);

  const toggleNotify = useCallback(() => {
    const next = !notifyEnabled;
    if (!next) {
      setNotifyEnabled(false);
      writeNotifyEnabled(getNotifyPreferenceStorage(), false);
      message.info('待审批提醒已关闭');
      return;
    }
    // L4：先确认授权再落开关——被拒/不支持时回到关闭并一次性提示，开关
    // 必须反映实际能力，不能显示「已开启」却永远发不出通知。授权请求在
    // 点击手势内同步发起。
    void requestApprovalNotifyPermission().then((permission) => {
      if (permission === 'granted') {
        setNotifyEnabled(true);
        writeNotifyEnabled(getNotifyPreferenceStorage(), true);
        message.success('待审批提醒已开启');
        return;
      }
      setNotifyEnabled(false);
      writeNotifyEnabled(getNotifyPreferenceStorage(), false);
      message.warning(
        permission === null
          ? '当前浏览器不支持桌面通知，无法开启待审批提醒'
          : '通知授权被拒绝，无法开启待审批提醒；可在浏览器设置中恢复授权后重试',
      );
    });
  }, [notifyEnabled]);

  return { notifyEnabled, toggleNotify };
}
