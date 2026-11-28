// F1：RDP 桌面页（/rdp）。CONTRACT.md 8.1/8.7：
// - 创建时选 Windows 服务器与分辨率（预设 1280×800/1600×900/1920×1080，
//   dpi 固定 96）；会话进行中不提供 resize 控件（分辨率创建时固定）；
// - 画布由 guacamole-common-js 管理（Client + WebSocketTunnel 直连
//   /api/rdp/sessions/{id}/ws，不经 ws.ts；契约 6.5 guacamole 子协议、文本帧透传）；
// - 连接/断开状态显示；剪贴板（双向）与全屏按钮；空闲提示；
// - .guac 录制只在回放页展示元数据与下载，本页不做回放入口；
// - 卸载：client.disconnect（内部关 WS）与键鼠/display 全量清理。
// 00017 授权模型与终端页同构（../term/grantFlow 共用纯函数）：申请带理由、
// 批准后长期有效直到管理员撤销；管理员可在本页查看/撤销全部用户的授权。

import {
  DesktopOutlined,
  DisconnectOutlined,
  ExpandOutlined,
  ReloadOutlined,
} from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import {
  Alert,
  Button,
  Card,
  Flex,
  Form,
  Input,
  Modal,
  Select,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
} from 'antd';
import type { TableColumnsType } from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import Guacamole from 'guacamole-common-js';

import { api } from '../../api/client';
import { qk } from '../../api/queryKeys';
import type { components } from '../../api/schema';
import { AdminLoading, QueryErrorState } from '../../components/admin/AdminStates';
import { message } from '../../components/antdMessage';
import {
  ApiRequestError,
  describeFailure,
  failureFromError,
  toApiFailure,
  writeHeaders,
  type ApiFailure,
} from '../../components/admin/apiError';
import { formatDateTime } from '../../components/admin/format';
import PageHeader from '../../components/PageHeader';
import { hasAnyPermission, PERMS } from '../../lib/rbacPermissions';
import { useMe } from '../auth/useMe';
import { formatBytes, formatDurationClock } from '../term/format';
import {
  clearStoredGrantApprovalId,
  countReasonChars,
  describeGrantAlreadyHeld,
  describeSessionConflict,
  grantRefetchIntervalMs,
  GRANT_REASON_MAX,
  hasGrantForServer,
  isGrantAnchorOwner,
  readStoredGrantApprovalId,
  storeGrantApprovalId,
} from '../term/grantFlow';
import GrantAdminPanel from '../term/GrantAdminPanel';
import { markSessionEnded, SESSION_END_REFETCH_DELAY_MS } from '../term/sessionList';
import { describeTermFailure } from '../term/termCodes';
import {
  RdpSessionController,
  rdpWsUrl,
  type GuacamoleFactory,
  type RdpSessionState,
} from './rdpSession';
import '../../styles/admin.css';
import '../../styles/term.css';

type Server = components['schemas']['Server'];
type RdpSession = components['schemas']['RdpSession'];

/** 分辨率预设（契约 8.7；dpi 固定 96）。 */
const RESOLUTION_PRESETS = [
  { label: '1280×800', value: '1280x800' },
  { label: '1600×900', value: '1600x900' },
  { label: '1920×1080', value: '1920x1080' },
];

const RDP_DPI = 96;

/**
 * 创建会话失败的页内文案（对齐 TermPage 的 describeTermCreateFailure，
 * p2 sprint 4）：RDP_SESSION_EXISTS 场景化改写——断开后立刻点「新建会话」
 * 时旧会话还在异步收尾（rdpx bridge 停止+封盘+关行，日志
 * "bridge goroutines did not stop in time"，实测约 2.3s），通用文案
 * 「该服务器已有活动 RDP 会话（server already has an active rdp
 * session）」会让刚断开的用户困惑——补充收尾时序的解释。00017：错误体带
 * holder_display_name 时点名占用者；授权已无「消费」概念，不再解释
 * 授权未被消耗。其余错误码回落 describeTermFailure。
 */
// eslint-disable-next-line react-refresh/only-export-components -- 纯函数导出供单测
export function describeRdpCreateFailure(failure: ApiFailure): string {
  const conflict = describeSessionConflict('rdp', failure);
  if (conflict !== null) {
    return conflict;
  }
  if (failure.code === 'RDP_SESSION_EXISTS') {
    return '该服务器已有活动 RDP 会话；若您刚断开上一会话，通常数秒内完成收尾，请稍候重试。';
  }
  return describeTermFailure(failure);
}

/**
 * 服务器下拉选项（p3 sprint 2）：网络设备（device_kind=network_device，
 * 即交换机/路由器，os 恒 'network'）直接过滤不渲染——契约 3.2 约定 6
 * 「RDP 对一切 network_device 返回 400 RDP_UNSUPPORTED」服务端已拦
 * （rdpx.Open 非 windows 即 ErrUnsupported），此前前端只按 os!=='windows'
 * 禁用，网络设备以禁用项混入「远程桌面」选择器，且「仅 Windows 服务器
 * 支持 RDP」的禁用提示对网络设备语义错位（它们不是桌面系统，谈不上
 * Windows 与否）。Linux 服务器保留禁用项：提示语对其准确，且能看到
 * 资产全貌。
 */
// eslint-disable-next-line react-refresh/only-export-components -- 纯函数导出供单测
export function buildRdpServerOptions(servers: Server[]) {
  return servers
    .filter((server) => server.device_kind !== 'network_device')
    .map((server) =>
      server.os === 'windows'
        ? { value: server.id, label: `${server.name}（${server.host}）` }
        : {
            value: server.id,
            label: `${server.name}（${server.host}）`,
            disabled: true,
            title: '仅 Windows 服务器支持 RDP',
          },
    );
}

function parseResolution(value: string): { width: number; height: number } {
  const match = /^(\d+)x(\d+)$/.exec(value);
  const width = match ? Number(match[1]) : 1280;
  const height = match ? Number(match[2]) : 800;
  return { width, height };
}

/** 生产注入：guacamole-common-js 适配到 GuacamoleFactory。 */
const guacamoleFactory: GuacamoleFactory = {
  createTunnel: (wsUrl) => new Guacamole.WebSocketTunnel(wsUrl),
  createClient: (tunnel) => new Guacamole.Client(tunnel),
  createKeyboard: (element) => new Guacamole.Keyboard(element as unknown as Element),
  createMouse: (element) => new Guacamole.Mouse(element as unknown as Element),
};

export default function RdpPage() {
  const queryClient = useQueryClient();
  const [serverId, setServerId] = useState<string | null>(null);
  const [resolution, setResolution] = useState('1280x800');
  const [active, setActive] = useState<RdpSession | null>(null);
  const [state, setState] = useState<RdpSessionState | null>(null);
  const [createError, setCreateError] = useState<ApiFailure | null>(null);
  // 00017：JIT RDP 授权（与终端同流程，../term/grantFlow 共用）：申请带理由
  // → 他人批准 → 长期有效直到管理员撤销。审批 id 存 sessionStorage，刷新后
  // 按 id 恢复申请状态；startedAt 是本轮轮询的起点（有界轮询的窗口计时）。
  const meQuery = useMe();
  const permissions = meQuery.data?.permissions ?? [];
  // M4（走查 medium）：申请锚点按用户隔离——恢复/展示/清理都要当前用户 id。
  const currentUserId = meQuery.data?.user.id ?? '';
  const [grantTracking, setGrantTracking] = useState<{ id: string; startedAt: number } | null>(
    () => {
      const stored = readStoredGrantApprovalId('rdp', currentUserId);
      return stored === null ? null : { id: stored, startedAt: Date.now() };
    },
  );
  const grantTrackingId = grantTracking?.id ?? null;
  const [grantModalOpen, setGrantModalOpen] = useState(false);
  const [grantForm] = Form.useForm<{ reason: string }>();
  const [grantError, setGrantError] = useState<string | null>(null);
  // 撤销授权需要 user:write（管理员），与服务端 DELETE /api/rdp/grants/{id}
  // 的权限收敛一致；权限按按钮隐藏，越权请求仍由服务端拒绝。
  const canManageGrants = hasAnyPermission(permissions, [PERMS.usersWrite]);
  const [clipboardOpen, setClipboardOpen] = useState(false);
  const [clipboardDraft, setClipboardDraft] = useState('');
  const stageRef = useRef<HTMLDivElement>(null);
  const controllerRef = useRef<RdpSessionController | null>(null);

  const serversQuery = useQuery({
    queryKey: qk.servers,
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/servers');
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
  });

  const sessionsQuery = useQuery({
    queryKey: qk.rdpSessions({}),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/rdp/sessions', {
        params: { query: { limit: 50 } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
  });

  const windowsServers = useMemo(
    () => (serversQuery.data ?? []).filter((server) => server.os === 'windows'),
    [serversQuery.data],
  );

  // 未手动选择时默认第一台 Windows 服务器（render 期派生，不经 effect）。
  const effectiveServerId = serverId ?? windowsServers[0]?.id ?? null;

  const grantMutation = useMutation({
    mutationFn: async (input: { serverId: string; reason: string }) => {
      const { data, error, response } = await api.POST('/api/rdp/grants', {
        params: { header: writeHeaders() },
        body: { server_id: input.serverId, reason: input.reason },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: (data) => {
      const approvalId = data?.approval?.id ?? null;
      if (approvalId) {
        storeGrantApprovalId('rdp', approvalId, currentUserId);
        setGrantTracking({ id: approvalId, startedAt: Date.now() });
      }
      setGrantModalOpen(false);
      grantForm.resetFields();
      message.info('RDP 授权申请已提交，等待审批者批准；批准后长期有效，管理员可随时撤销。');
    },
    onError: (error) => {
      const failure = failureFromError(error);
      // 同一用户对同一服务器已有有效授权：409 在表单内给可操作提示
      //（引导直接开会话），不再让用户重填理由。
      // M2（走查 medium）：「已有授权」（CONFLICT）与降级模式
      // NO_SECOND_APPROVER 同为 409，按错误码区分——否则后者被误报成
      // 「你已有该服务器的授权」。
      if (failure.status === 409 && failure.code === 'CONFLICT') {
        setGrantError(describeGrantAlreadyHeld('rdp'));
        return;
      }
      setGrantError(describeFailure(failure));
    },
  });

  const grantQuery = useQuery({
    queryKey: ['approvals', 'grant', 'rdp', grantTrackingId],
    enabled: grantTrackingId !== null,
    // M3（走查 medium）：有界轮询改为「5s×5 分钟 → 20s 降频 → 审批窗口
    // （expires_at+宽限）到点停止」，与 TermPage 同一纯函数口径。
    refetchInterval: (query) =>
      grantRefetchIntervalMs(
        query.state.data?.status,
        Date.now() - (grantTracking?.startedAt ?? 0),
        grantTracking === null || query.state.data === undefined
          ? null
          : new Date(query.state.data.expires_at).getTime() - grantTracking.startedAt,
      ),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/approvals/{id}', {
        params: { path: { id: grantTrackingId ?? '' } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
  });

  const grantApproved = grantQuery.data?.status === 'approved';
  const grantDenied = grantQuery.data?.status === 'denied';
  const grantExpired = grantQuery.data?.status === 'expired';
  const grantSettled = grantApproved || grantDenied || grantExpired;
  // L1（走查 low）：404/403 表示审批确实不存在或无权查看（已清理等）——
  // 此时清锚点；网络/服务端错误可能是瞬时故障，保留锚点等自动重试。
  const grantGone =
    grantQuery.error instanceof ApiRequestError &&
    (grantQuery.error.failure.status === 404 || grantQuery.error.failure.status === 403);
  // 有界轮询的到点提示需要一个随时间前进的「当前时刻」（render 期禁止
  // 直接调 Date.now()）：仅在有申请跟踪时开 1s 心跳（ApprovalCard 同模式）。
  const [now, setNow] = useState(() => Date.now());
  // L2（走查 low）：到点判定与 refetchInterval 同一纯函数口径——到点后
  // 心跳一并停掉（活动远程桌面期间每秒重渲染没有意义）。
  const grantPollExhausted =
    grantQuery.data?.status === 'pending' &&
    grantTracking !== null &&
    grantRefetchIntervalMs(
      'pending',
      now - grantTracking.startedAt,
      new Date(grantQuery.data.expires_at).getTime() - grantTracking.startedAt,
    ) === false;
  useEffect(() => {
    const startedAt = grantTracking?.startedAt;
    if (startedAt === undefined || grantQuery.data?.status !== 'pending') {
      return undefined;
    }
    // 审批窗口到期时刻相对本轮轮询起点（毫秒）；数据未到时 null——降频继续。
    const deadlineFromStart =
      grantQuery.data === undefined
        ? null
        : new Date(grantQuery.data.expires_at).getTime() - startedAt;
    const timer = window.setInterval(() => {
      const tick = Date.now();
      // L2：到点（与 refetchInterval 同一判定）后心跳停摆——活动远程桌面
      // 期间每秒重渲染没有意义；`now` 冻结在最后值（exhausted 提示已定形）。
      if (grantRefetchIntervalMs('pending', tick - startedAt, deadlineFromStart) === false) {
        window.clearInterval(timer);
        return;
      }
      setNow(tick);
    }, 1000);
    return () => window.clearInterval(timer);
  }, [grantTracking?.startedAt, grantQuery.data?.status, grantQuery.data]);

  // 申请状态终态收敛（对齐 TermPage）：批准 → 失效可用授权列表；拒绝/过期/
  // 读取失败 → 清掉 sessionStorage 锚点。批准后同样清除：长期有效授权由
  // GET /api/rdp/grants 自身可见。
  // M4：读回的审批不属于当前用户（同标签页换人登录后的残留锚点）时，
  // 展示被 grantApprovalId 门控，这里把存储锚点清掉。
  const grantOwned =
    grantQuery.data === undefined || isGrantAnchorOwner(grantQuery.data, currentUserId);
  const grantApprovalId = grantOwned ? grantTrackingId : null;
  useEffect(() => {
    if (grantTrackingId === null) {
      return;
    }
    if (grantQuery.data !== undefined && !isGrantAnchorOwner(grantQuery.data, currentUserId)) {
      clearStoredGrantApprovalId('rdp');
      return;
    }
    // L1：终态或确实不存在/无权查看（404/403）才清锚点；网络/服务端错误
    // 可能是瞬时故障，保留锚点等轮询恢复。
    if (grantSettled || grantGone) {
      clearStoredGrantApprovalId('rdp');
    }
    if (grantApproved) {
      void queryClient.invalidateQueries({ queryKey: ['rdp', 'available-grants'] });
    }
  }, [currentUserId, grantApproved, grantGone, grantQuery.data, grantSettled, grantTrackingId, queryClient]);

  // 第 2 轮走查（low）：他人批准后审批队列里该行消失，发起人侧此前没有
  // 「你有 1 条已批准的授权」入口。这里读 GET /api/rdp/grants（00017：返回
  // 本人全部有效授权，长期有效直到撤销）。
  const availableGrantsQuery = useQuery({
    // H1（走查 high）：管理员视图返回全部用户的有效授权——按发起人过滤到
    // 本人（后端对非管理员忽略该参数）；否则管理员看到的是他人授权，
    // 「你已有该服务器的授权」误判会让管理员无法申请。key 带用户 id：
    // 换人登录后按人重取。
    queryKey: ['rdp', 'available-grants', currentUserId],
    enabled: currentUserId !== '',
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/rdp/grants', {
        params: { query: { requested_by: currentUserId } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
    refetchInterval: 15_000,
  });
  const availableGrants = availableGrantsQuery.data ?? [];
  // 已有该服务器的本人有效授权：申请前直接引导开会话，不让用户填完理由再吃 409。
  const hasGrantForSelected = hasGrantForServer(availableGrants, effectiveServerId, currentUserId);

  const createMutation = useMutation({
    mutationFn: async (target: { serverId: string; width: number; height: number }) => {
      const { data, error, response } = await api.POST('/api/rdp/sessions', {
        params: { header: writeHeaders() },
        body: {
          server_id: target.serverId,
          width: target.width,
          height: target.height,
          dpi: RDP_DPI,
        },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: async (created) => {
      setCreateError(null);
      setState(null);
      setActive(created.session);
      await queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) });
    },
    onError: (error) => {
      const failure = failureFromError(error);
      setCreateError(failure);
      // 409 场景（对齐 TermPage）：断开后立刻「新建会话」时，服务端
      // bridge 停止+封盘+关行是异步收尾，旧会话仍占位（契约 5.14 同
      // 服务器单会话）。失效会话列表让用户看到占用中的行；文案
      // （describeRdpCreateFailure）点名占用者（错误体带
      // holder_display_name 时）或引导稍候重试，不自动重发——自动重试
      // 会对他人会话反复打请求。
      if (failure.code === 'RDP_SESSION_EXISTS') {
        void queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) });
      }
    },
  });

  // 会话视图生命周期：active 变化 → 新建 controller（连接、挂画布、桥输入），
  // 断开/卸载 → dispose（WS/键鼠/display 全清）。
  useEffect(() => {
    const stage = stageRef.current;
    if (!active || !stage) {
      return undefined;
    }
    const controller = new RdpSessionController({
      session: active,
      wsUrl: rdpWsUrl(active.id),
      mountCanvas: (canvas) => {
        stage.appendChild(canvas as unknown as HTMLElement);
      },
      keyboardElement: stage,
      factory: guacamoleFactory,
    });
    controllerRef.current = controller;
    const unsubscribe = controller.subscribe(setState);

    const observer = new ResizeObserver(() => {
      controller.applyScale(stage.clientWidth, stage.clientHeight);
    });
    observer.observe(stage);
    // 初次按容器尺寸缩放一次。
    controller.applyScale(stage.clientWidth, stage.clientHeight);

    return () => {
      observer.disconnect();
      unsubscribe();
      controller.dispose();
      controllerRef.current = null;
    };
  }, [active]);

  // 会话断开（任何原因）：乐观把列表中当前行置为已结束（页头已提示
  // 「连接已断开」，列表不再残留「进行中/录制中…」与之矛盾——p2
  // sprint 4），并延迟到服务端收尾完成后再失效会话/录制列表（契约
  // 8.4）拉取真实数据。断开瞬间 bridge 收尾未完成（实测约 2.3s），
  // 立即 refetch 拿回的仍是 active 行，会把乐观值盖回「进行中」。
  const ended = state !== null && (state.phase === 'disconnected' || state.phase === 'failed');
  useEffect(() => {
    if (!ended || !active) {
      return;
    }
    const endedAtIso = new Date().toISOString();
    queryClient.setQueryData<RdpSession[]>(qk.rdpSessions({}), (previous) =>
      previous ? markSessionEnded(previous, active.id, endedAtIso) : previous,
    );
    // fire-and-forget：页面卸载后 invalidate 只把 query 标记 stale（无
    // observer 不发请求），无害；而清掉定时器会丢掉录制列表的补偿刷新
    // （新建会话成功只 invalidate 会话列表）。
    window.setTimeout(() => {
      void queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) });
      void queryClient.invalidateQueries({ queryKey: qk.rdpRecordings });
    }, SESSION_END_REFETCH_DELAY_MS);
  }, [ended, active, queryClient]);

  // 00017：请求不再携带 grant_id，服务端按「当前用户 + 服务器 + rdp 类型」
  // 查找有效授权（找不到 403 TERMINAL_APPROVAL_REQUIRED）。
  const connectWith = (targetServerId: string) => {
    const { width, height } = parseResolution(resolution);
    createMutation.mutate({ serverId: targetServerId, width, height });
  };

  const handleConnect = () => {
    if (!effectiveServerId) {
      return;
    }
    connectWith(effectiveServerId);
  };

  const handleFullscreen = useCallback(() => {
    const stage = stageRef.current;
    if (!stage) {
      return;
    }
    if (document.fullscreenElement) {
      void document.exitFullscreen();
    } else {
      void stage.requestFullscreen();
    }
  }, []);

  const handleSendClipboard = () => {
    controllerRef.current?.sendClipboard(clipboardDraft);
    setClipboardOpen(false);
  };

  const serverOptions = useMemo(
    () => buildRdpServerOptions(serversQuery.data ?? []),
    [serversQuery.data],
  );
  const selectedRdpServer = useMemo(
    () => windowsServers.find((server) => server.id === effectiveServerId) ?? null,
    [windowsServers, effectiveServerId],
  );

  const columns: TableColumnsType<RdpSession> = [
    {
      title: '服务器',
      dataIndex: 'server_name',
      render: (name: string) => (
        <span className="opsmind-admin-cell-title">{name || '（已删除）'}</span>
      ),
    },
    { title: '分辨率', width: 110, render: (_, session) => `${session.width}×${session.height}` },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      render: (status: string) =>
        status === 'active' ? <Tag color="processing">进行中</Tag> : <Tag>已结束</Tag>,
    },
    {
      title: '时长',
      key: 'duration',
      width: 110,
      render: (_, session) => {
        const start = new Date(session.started_at).getTime();
        const end = session.ended_at ? new Date(session.ended_at).getTime() : Date.now();
        return Number.isNaN(start) || Number.isNaN(end)
          ? '—'
          : formatDurationClock(Math.max(0, end - start));
      },
    },
    {
      title: '录制',
      key: 'recording',
      width: 120,
      render: (_, session) =>
        session.status === 'active'
          ? '录制中…'
          : session.has_recording
            ? formatBytes(session.bytes_written)
            : '—',
    },
    {
      title: '开始时间',
      dataIndex: 'started_at',
      width: 170,
      render: (value: string) => (
        <span className="opsmind-admin-meta">{formatDateTime(value)}</span>
      ),
    },
  ];

  const phaseText: Record<string, string> = {
    connecting: '正在连接网关…',
    waiting: '等待远端桌面响应…',
    connected: '已连接',
    disconnected: '连接已断开',
    failed: '连接失败',
  };

  return (
    <div className="opsmind-admin-page">
      <PageHeader
        title="桌面"
        description="Windows 远程桌面网关（guacamole；全程录制为 .guac，回放页提供下载）"
        extra={
          <Button
            icon={<ReloadOutlined />}
            onClick={() => {
              void queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) });
              void queryClient.invalidateQueries({ queryKey: qk.servers });
              // M3（走查 medium）：轮询到点暂停后，「刷新」重启本轮轮询窗口
              // 恢复查询（startedAt 重置即回到 5s 快轮询）。
              setGrantTracking((t) => (t === null ? t : { ...t, startedAt: Date.now() }));
            }}
          >
            刷新
          </Button>
        }
      />

      <Card size="small" title="连接桌面" style={{ marginBottom: 16 }}>
        <Flex vertical gap={8}>
          <Space wrap>
            <Select
              style={{ minWidth: 300 }}
              placeholder="选择 Windows 服务器"
              value={effectiveServerId ?? undefined}
              options={serverOptions}
              onChange={(value) => {
                setServerId(value ?? null);
                // L3（走查 low）：切换服务器后旧的开会话错误不再适用，随切换清除。
                setCreateError(null);
              }}
              loading={serversQuery.isLoading}
              aria-label="选择 Windows 服务器"
              // 同 TermPage：资产量级无需虚拟化，避免底部选项缺 DOM
              //（无障碍/E2E 定位失效）。
              virtual={false}
            />
            <Select
              style={{ minWidth: 140 }}
              value={resolution}
              options={RESOLUTION_PRESETS}
              onChange={setResolution}
              disabled={Boolean(active)}
              aria-label="分辨率"
            />
            <Button
              type="primary"
              icon={<DesktopOutlined />}
              loading={createMutation.isPending}
              disabled={!effectiveServerId || Boolean(active)}
              onClick={handleConnect}
            >
              连接
            </Button>
          </Space>
          {active ? (
            <Alert
              type="info"
              showIcon
              title={`当前会话分辨率 ${active.width}×${active.height}（dpi ${active.dpi}）。RDP 不支持运行中调整分辨率；浏览器窗口变化由画面自动缩放适配。`}
            />
          ) : null}
          {/* L3（走查 low）：403 申请横幅只在「尚无本人有效授权」时显示——
              授权到达（轮询批准/列表出现本人授权）后旧错误已无意义。 */}
          {createError !== null && !hasGrantForSelected && !grantApproved ? (
            <Alert
              type="error"
              showIcon
              title={describeRdpCreateFailure(createError)}
              action={
                createError.code === 'TERMINAL_APPROVAL_REQUIRED' ? (
                  <Button
                    size="small"
                    disabled={!effectiveServerId}
                    onClick={() => {
                      // 已有该服务器的有效授权（列表晚到）：直接引导开会话，
                      // 不让用户填完理由再吃 409。
                      if (hasGrantForSelected) {
                        message.info('你已有该服务器的 RDP 授权，可直接连接桌面。');
                        return;
                      }
                      setGrantError(null);
                      setGrantModalOpen(true);
                    }}
                  >
                    申请 RDP 授权
                  </Button>
                ) : undefined
              }
            />
          ) : null}
          {grantApprovalId && grantQuery.data?.status === 'pending' ? (
            <Alert
              type="info"
              showIcon
              data-testid="rdp-grant-pending"
              title="RDP 授权申请审批中，批准后即可连接桌面。"
              description="授权经他人批准后长期有效，管理员可随时撤销。本页自动查询审批状态：前 5 分钟每 5 秒一次，之后每 20 秒一次，至审批窗口结束；长时间无进展可点页头「刷新」恢复查询。"
            />
          ) : null}
          {grantPollExhausted ? (
            <Alert
              type="warning"
              showIcon
              title="申请仍在等待审批（自动查询已暂停）"
              description="该申请的审批窗口已到期；若已被批准，「你有已批准授权」提示会自动出现。点页头「刷新」可重新开始查询审批状态。"
            />
          ) : null}
          {grantDenied ? (
            <Alert
              type="warning"
              showIcon
              data-testid="rdp-grant-denied"
              title="RDP 授权申请未获批准，可重新申请。"
              description={grantQuery.data?.note ? `审批者备注：${grantQuery.data.note}` : undefined}
            />
          ) : null}
          {grantExpired ? (
            <Alert type="warning" showIcon title="RDP 授权申请已过期，请重新申请。" />
          ) : null}
          {grantApproved ? (
            <Alert
              type="success"
              showIcon
              data-testid="rdp-grant-approved"
              title="RDP 授权已批准，选中该服务器后点「连接」即可开会话。"
            />
          ) : null}
          {/* 第 2 轮走查（low）：已批准的 RDP 授权在审批队列里不再可见，
              发起人侧需要明确入口。00017：授权长期有效直到撤销。 */}
          {availableGrants.length > 0 ? (
            <Alert
              type="success"
              showIcon
              data-testid="rdp-available-grants"
              title={`你有 ${availableGrants.length} 条已批准的 RDP 授权`}
              description="授权经他人批准后长期有效，管理员可随时撤销；选中对应服务器后点「连接」即可开会话。"
            />
          ) : null}
          {hasGrantForSelected && selectedRdpServer ? (
            <Alert
              type="info"
              showIcon
              data-testid="rdp-grant-held"
              title={`你已有「${selectedRdpServer.name}」的 RDP 授权，点「连接」直接开会话`}
            />
          ) : null}
        </Flex>
      </Card>

      <Modal
        title={selectedRdpServer ? `申请 RDP 授权：${selectedRdpServer.name}` : '申请 RDP 授权'}
        open={grantModalOpen}
        // L4（走查 low）：提交中禁止关闭（Esc/遮罩/取消都走 onCancel）——
        // 失败提示只展示在弹窗里，先关闭会丢失错误反馈。
        onCancel={() => {
          if (grantMutation.isPending) {
            return;
          }
          setGrantModalOpen(false);
        }}
        okText="提交申请"
        confirmLoading={grantMutation.isPending}
        // M5（走查 medium）：交给 Form.submit()（自带校验与收尾），不再手写
        // validateFields().then(...)——后者在校验失败时留下未处理的 Promise 拒绝。
        onOk={() => grantForm.submit()}
      >
        {/* 00017：申请理由必填（1–500 字，写入审批记录供审批者判断）。 */}
        <Form<{ reason: string }>
          form={grantForm}
          layout="vertical"
          requiredMark={false}
          initialValues={{ reason: '' }}
          onFinish={({ reason }) => {
            if (!effectiveServerId) {
              return;
            }
            grantMutation.mutate({ serverId: effectiveServerId, reason: reason.trim() });
          }}
        >
          <Form.Item
            name="reason"
            label="申请理由"
            rules={[
              { required: true, whitespace: true, message: '请填写申请理由' },
              { max: GRANT_REASON_MAX, message: `申请理由不能超过 ${GRANT_REASON_MAX} 个字符` },
            ]}
            extra="说明需要在该服务器上执行的操作与目的，审批者据此判断是否放行；理由会写入审批记录。"
          >
            <Input.TextArea
              rows={4}
              // 建议：按码点计数（后端按 rune 计数）——Emoji 代理对显示 1 个
              // 字符，字数显示与表单校验、后端口径一致。
              count={{ show: true, strategy: countReasonChars, max: GRANT_REASON_MAX }}
              maxLength={GRANT_REASON_MAX}
              placeholder="例如：需要登录 win-prod-01 排查 IIS 站点异常，查看事件日志"
              aria-label="申请理由"
            />
          </Form.Item>
        </Form>
        {grantError ? (
          <Alert
            type="warning"
            showIcon
            title={grantError}
            closable
            onClose={() => setGrantError(null)}
          />
        ) : null}
      </Modal>

      {active ? (
        <Card size="small" style={{ marginBottom: 16 }} styles={{ body: { padding: 12 } }}>
          <div className="opsmind-rdp-shell">
            <div className="opsmind-term-header">
              <div className="opsmind-term-header-meta">
                <Typography.Text strong>{active.server_name || 'RDP 会话'}</Typography.Text>
                <Tag
                  color={
                    state?.phase === 'connected'
                      ? 'green'
                      : state?.phase === 'failed'
                        ? 'red'
                        : 'processing'
                  }
                >
                  {state ? (phaseText[state.phase] ?? state.phase) : '正在初始化…'}
                </Tag>
                {state?.phase === 'connected' ? <Tag color="green">● 录制中</Tag> : null}
                {state?.error ? (
                  <Typography.Text type="danger">{state.error}</Typography.Text>
                ) : null}
              </div>
              <Space>
                <Button
                  icon={<ExpandOutlined />}
                  disabled={state?.phase !== 'connected'}
                  onClick={handleFullscreen}
                >
                  全屏
                </Button>
                <Button
                  icon={<DisconnectOutlined />}
                  disabled={ended}
                  onClick={() => {
                    // 不在此 invalidate 会话列表：断开瞬间服务端还在收尾
                    // （约 2.3s），立即 refetch 拿回 active 行会盖掉下方
                    // ended effect 的乐观更新——统一由该 effect 处理。
                    controllerRef.current?.disconnectByUser();
                  }}
                >
                  断开
                </Button>
                <Button
                  type="primary"
                  icon={<ReloadOutlined />}
                  onClick={() => {
                    setActive(null);
                    setState(null);
                    if (effectiveServerId) {
                      connectWith(effectiveServerId);
                    }
                  }}
                >
                  新建会话
                </Button>
              </Space>
            </div>

            {state?.phase === 'waiting' || state?.phase === 'connecting' ? (
              <div className="opsmind-rdp-idle-hint" role="status">
                <Typography.Text strong>正在建立 RDP 连接</Typography.Text>
                <span>经 guacd 网关握手并注入凭据，通常需要数秒。</span>
              </div>
            ) : null}
            {ended ? (
              <Alert
                type={state?.phase === 'failed' ? 'error' : 'warning'}
                showIcon
                title={
                  state?.phase === 'failed'
                    ? `连接失败：${state.error ?? '未知错误'}。请确认 guacd 已配置、服务器凭据可用后新建会话。`
                    : '连接已断开。录制将出现在「回放」页（仅下载）；如需继续操作请新建会话。'
                }
              />
            ) : null}

            <div
              ref={stageRef}
              className="opsmind-rdp-stage"
              tabIndex={0}
              data-testid="rdp-stage"
              aria-label="远程桌面画面"
            >
              {state?.phase === 'connected' ? (
                <div
                  className="opsmind-rdp-idle-hint"
                  style={{
                    position: 'absolute',
                    top: 8,
                    right: 8,
                    bottom: 'auto',
                    inset: 'auto',
                    left: 'auto',
                    background: 'var(--color-overlay-media-bg)',
                    padding: '4px 10px',
                    fontSize: 12,
                  }}
                  role="note"
                >
                  点击画面以启用键盘输入；空闲 30 分钟自动断开
                </div>
              ) : null}
            </div>

            <Space wrap>
              <Button onClick={() => setClipboardOpen(true)} disabled={ended}>
                剪贴板
              </Button>
              {state?.remoteClipboard !== null && state?.remoteClipboard !== undefined ? (
                <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                  远端剪贴板已同步（在剪贴板对话框查看/复制）
                </Typography.Text>
              ) : null}
            </Space>
          </div>
        </Card>
      ) : null}

      {/* 00017：管理员授权管理（权限 user:write；服务端同权限收敛），与
          终端页同构（../term/GrantAdminPanel）。 */}
      {canManageGrants ? (
        <Card size="small" title="授权管理" style={{ marginBottom: 16 }}>
          <GrantAdminPanel kind="rdp" testId="rdp-grant-admin" />
        </Card>
      ) : null}

      <Card size="small" title="会话记录">
        {sessionsQuery.isLoading ? (
          <AdminLoading />
        ) : sessionsQuery.error ? (
          <QueryErrorState
            error={sessionsQuery.error}
            onRetry={() => void queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) })}
          />
        ) : (
          <Table
            rowKey="id"
            size="small"
            columns={columns}
            dataSource={sessionsQuery.data ?? []}
            pagination={{ pageSize: 10, hideOnSinglePage: true }}
            locale={{ emptyText: '暂无 RDP 会话' }}
            // e2e/走查定位锚点：管理员在本页还有「授权管理」表格（行内同样
            // 出现服务器名），按服务器找会话行必须限定到本表格内部。
            data-testid="rdp-session-list"
          />
        )}
      </Card>

      <Modal
        title="远程剪贴板"
        open={clipboardOpen}
        onCancel={() => setClipboardOpen(false)}
        onOk={handleSendClipboard}
        okText="发送到远端"
        cancelText="关闭"
      >
        <Flex vertical gap={8}>
          <Typography.Text type="secondary">
            发送：把下方文本写入远端剪贴板；接收：远端复制的内容会显示在此。
          </Typography.Text>
          <Input.TextArea
            rows={4}
            value={clipboardDraft}
            onChange={(event) => setClipboardDraft(event.target.value)}
            placeholder="输入要发送到远端桌面的文本"
            aria-label="剪贴板文本"
          />
          {state?.remoteClipboard ? (
            <Tooltip title="远端最近一次复制的内容">
              <Input.TextArea
                rows={3}
                value={state.remoteClipboard}
                readOnly
                aria-label="远端剪贴板内容"
              />
            </Tooltip>
          ) : null}
        </Flex>
      </Modal>
    </div>
  );
}
