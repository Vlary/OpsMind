// F1：终端页（CONTRACT.md 8.1 /term）。
// 服务器选择 → 创建会话 → xterm 实时终端；会话列表与接入。
// 仅 SSH 通道服务器可开终端（契约 2.7/8.7）：WinRM 认证（password_ntlm/
// password_basic）项禁用并提示；windows+SSH 可选但提示需内置 OpenSSH Server。
// 00017 授权模型：会话需「他人批准的授权」，批准后长期有效、管理员可随时
// 撤销——申请走带理由的表单（POST /api/term/grants），申请状态经
// sessionStorage 锚点在刷新后恢复；管理员可在本页查看/撤销全部用户的授权。

import { CodeOutlined, PlayCircleOutlined, ReloadOutlined } from '@ant-design/icons';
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
  Typography,
} from 'antd';
import type { TableColumnsType } from 'antd';
import { useEffect, useMemo, useState } from 'react';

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
import '../../styles/admin.css';
import '../../styles/term.css';
import { telnetNetdevNotice, termChannelOf, termServerOptionLabel } from './serverOptions';
import GrantAdminPanel from './GrantAdminPanel';
import TermLive from './TermLive';
import { describeTermFailure } from './termCodes';
import { markSessionEnded, BYTES_FINALIZING, SESSION_END_REFETCH_DELAY_MS } from './sessionList';
import { formatBytes, formatDurationClock } from './format';
import {
  clearStoredGrantApprovalId,
  describeGrantAlreadyHeld,
  countReasonChars,
  describeSessionConflict,
  grantRefetchIntervalMs,
  GRANT_REASON_MAX,
  hasGrantForServer,
  isGrantAnchorOwner,
  readStoredGrantApprovalId,
  storeGrantApprovalId,
} from './grantFlow';

type TerminalSession = components['schemas']['TerminalSession'];

/** 会话创建时的默认尺寸（TermLive 挂载后 fit 会按视口上报真实值）。 */
const DEFAULT_COLS = 120;
const DEFAULT_ROWS = 40;

// 通道判定与下拉文案（termChannelOf / termServerOptionLabel）三期 p3
// sprint 3 抽至 ./serverOptions 共享（ChatPage 复用同一口径，单测导入
// 路径已同步迁移）。

/** 会话时长（ms）；活动会话显示进行中。 */
// eslint-disable-next-line react-refresh/only-export-components -- 纯函数导出供单测
export function sessionDuration(session: TerminalSession): number | null {
  const started = new Date(session.started_at).getTime();
  if (Number.isNaN(started)) {
    return null;
  }
  const end = session.ended_at ? new Date(session.ended_at).getTime() : Date.now();
  if (Number.isNaN(end)) {
    return null;
  }
  return Math.max(0, end - started);
}

/**
 * 创建会话失败的页内文案。TERM_SESSION_EXISTS 场景化改写：断开后立刻
 * 点「新建会话」时旧会话还在异步收尾（封盘+关行，秒级），通用文案
 * 「该服务器已有活动终端会话」会让刚断开的用户困惑——补充收尾时序的
 * 解释。00017：错误体带 holder_display_name 时点名占用者（用户据此区分
 * 自己残留还是他人的会话）；授权已无「消费」概念，不再解释授权未被消耗。
 */
// eslint-disable-next-line react-refresh/only-export-components -- 纯函数导出供单测
export function describeTermCreateFailure(failure: ApiFailure): string {
  const conflict = describeSessionConflict('term', failure);
  if (conflict !== null) {
    return conflict;
  }
  if (failure.code === 'TERM_SESSION_EXISTS') {
    return '该服务器已有活动终端会话；若您刚断开上一会话，通常数秒内完成收尾，请稍候重试。';
  }
  return describeTermFailure(failure);
}

export default function TermPage() {
  const queryClient = useQueryClient();
  const [serverId, setServerId] = useState<string | null>(null);
  const [active, setActive] = useState<TerminalSession | null>(null);
  const [createError, setCreateError] = useState<ApiFailure | null>(null);
  // 00017：JIT 终端授权。没有有效授权时开会话服务端 403
  // TERMINAL_APPROVAL_REQUIRED；「申请授权」弹出表单填写理由（00017 必填），
  // 批准后长期有效直到管理员撤销。申请提交成功后把审批 id 存 sessionStorage，
  // 刷新页面后按 id 恢复申请状态（无审批列表权限的用户也可按 id 读自己那条）；
  // startedAt 是本轮轮询的起点（有界轮询的窗口计时，刷新即重置）。
  const meQuery = useMe();
  const permissions = meQuery.data?.permissions ?? [];
  // M4（走查 medium）：申请锚点按用户隔离——恢复/展示/清理都要当前用户 id。
  const currentUserId = meQuery.data?.user.id ?? '';
  const [grantTracking, setGrantTracking] = useState<{ id: string; startedAt: number } | null>(
    () => {
      const stored = readStoredGrantApprovalId('term', currentUserId);
      return stored === null ? null : { id: stored, startedAt: Date.now() };
    },
  );
  const grantTrackingId = grantTracking?.id ?? null;
  const [grantModalOpen, setGrantModalOpen] = useState(false);
  const [grantForm] = Form.useForm<{ reason: string }>();
  const [grantError, setGrantError] = useState<string | null>(null);
  // 撤销授权需要 user:write（管理员），与服务端 DELETE /api/term/grants/{id}
  // 的权限收敛一致；权限按按钮隐藏，越权请求仍由服务端拒绝。
  const canManageGrants = hasAnyPermission(permissions, [PERMS.usersWrite]);
  // 「时长」列对进行中会话用 Date.now() 计算（sessionDuration），列表页
  // 本身不随数据失效刷新——加 1s 心跳驱动重渲染，active 会话的时长不再
  // 冻结在首次渲染值（评审发现；与页头时长的心跳一致）。now 同时作为
  // render 期的「当前时刻」来源（00017 有界轮询的到点提示用，规则禁止
  // render 期直接调 Date.now()，与 ApprovalCard 的 now 同模式）。
  const [now, setNowTick] = useState(() => Date.now());
  useEffect(() => {
    const timer = window.setInterval(() => setNowTick(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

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
    queryKey: qk.termSessions({}),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/term/sessions', {
        params: { query: { limit: 50 } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
  });

  const grantMutation = useMutation({
    mutationFn: async (input: { serverId: string; reason: string }) => {
      const { data, error, response } = await api.POST('/api/term/grants', {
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
        storeGrantApprovalId('term', approvalId, currentUserId);
        setGrantTracking({ id: approvalId, startedAt: Date.now() });
      }
      setGrantModalOpen(false);
      grantForm.resetFields();
      message.info('终端授权申请已提交，等待审批者批准；批准后长期有效，管理员可随时撤销。');
    },
    onError: (error) => {
      const failure = failureFromError(error);
      // 同一用户对同一服务器已有有效授权：409 在表单内给可操作提示
      //（引导直接开会话），不再让用户重填理由。
      // M2（走查 medium）：「已有授权」（CONFLICT）与降级模式
      // NO_SECOND_APPROVER 同为 409，按错误码区分——否则后者被误报成
      // 「你已有该服务器的授权」。
      if (failure.status === 409 && failure.code === 'CONFLICT') {
        setGrantError(describeGrantAlreadyHeld('term'));
        return;
      }
      setGrantError(describeFailure(failure));
    },
  });

  const grantQuery = useQuery({
    queryKey: ['approvals', 'grant', 'term', grantTrackingId],
    enabled: grantTrackingId !== null,
    // M3（走查 medium）：有界轮询改为「5s×5 分钟 → 20s 降频 → 审批窗口
    // （expires_at+宽限）到点停止」，同一纯函数口径（grantRefetchIntervalMs）。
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
  // M4：读回的审批不属于当前用户（同标签页换人登录后的残留锚点）时不
  // 展示任何申请状态；存储锚点由下方收敛 effect 清理。
  const grantOwned =
    grantQuery.data === undefined || isGrantAnchorOwner(grantQuery.data, currentUserId);
  const grantApprovalId = grantOwned ? grantTrackingId : null;
  // 到点提示与 refetchInterval 共用同一判定（避免两处口径漂移）。now 来自
  // 页头的 1s 心跳（render 期不直接调 Date.now()）。
  const grantPollExhausted =
    grantQuery.data?.status === 'pending' &&
    grantTracking !== null &&
    grantRefetchIntervalMs(
      'pending',
      now - grantTracking.startedAt,
      new Date(grantQuery.data.expires_at).getTime() - grantTracking.startedAt,
    ) === false;

  // 申请状态终态收敛：批准 → 失效可用授权列表（可开会话）；拒绝/过期/
  // 读取失败（如审批被清理）→ 清掉 sessionStorage 锚点，让「申请授权」
  // 入口回到初始态。锚点在批准后同样清除：长期有效授权由 GET
  // /api/term/grants 自身可见，不再依赖单条审批。
  useEffect(() => {
    if (grantTrackingId === null) {
      return;
    }
    // M4：读回的审批不属于当前用户（同标签页换人登录后的残留锚点），
    // 展示已被 grantApprovalId 门控，这里把存储锚点清掉。
    if (grantQuery.data !== undefined && !isGrantAnchorOwner(grantQuery.data, currentUserId)) {
      clearStoredGrantApprovalId('term');
      return;
    }
    // L1：终态或确实不存在/无权看（404/403）才清锚点；网络/服务端错误
    // 可能是瞬时故障，保留锚点等轮询恢复。
    if (grantSettled || grantGone) {
      clearStoredGrantApprovalId('term');
    }
    if (grantApproved) {
      void queryClient.invalidateQueries({ queryKey: ['term', 'available-grants'] });
    }
  }, [currentUserId, grantApproved, grantGone, grantQuery.data, grantSettled, grantTrackingId, queryClient]);

  // 第 2 轮走查（low）：他人批准后审批队列里该行消失，发起人侧此前没有任何
  // 「你有 1 条已批准的授权」入口，只能自己去终端页盲试。这里直接读
  // GET /api/term/grants（00017：返回本人全部有效授权，长期有效直到撤销）。
  const availableGrantsQuery = useQuery({
    // H1（走查 high）：管理员视图返回全部用户的有效授权——必须按发起人
    // 过滤到本人（后端对非管理员忽略该参数）；否则管理员看到的「你有 N 条
    // 已批准授权」实为他人授权，「你已有该服务器的授权」误判还会让他无法
    // 申请。key 带用户 id：换人登录后按人重取。
    queryKey: ['term', 'available-grants', currentUserId],
    enabled: currentUserId !== '',
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/term/grants', {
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

  const createMutation = useMutation({
    mutationFn: async (target: { serverId: string }) => {
      const { data, error, response } = await api.POST('/api/term/sessions', {
        params: { header: writeHeaders() },
        body: {
          server_id: target.serverId,
          cols: DEFAULT_COLS,
          rows: DEFAULT_ROWS,
        },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: async (created) => {
      setCreateError(null);
      setActive(created.session);
      await queryClient.invalidateQueries({ queryKey: qk.termSessions({}) });
    },
    onError: (error) => {
      const failure = failureFromError(error);
      setCreateError(failure);
      // 409 场景：断开后立刻「新建会话」时，服务端封盘+关闭会话行是
      // 异步收尾，旧会话仍占位（契约 5.13 同服务器单会话）。失效会话
      // 列表让用户看到占用中的行；文案（describeTermCreateFailure）
      // 点名占用者（错误体带 holder_display_name 时）或引导稍候重试，
      // 不自动重发——自动重试会对他人会话反复打请求。
      if (failure.code === 'TERM_SESSION_EXISTS') {
        void queryClient.invalidateQueries({ queryKey: qk.termSessions({}) });
      }
    },
  });

  // 会话结束（closed 帧/异常断开/手动断开）：乐观把列表中该行置为已结束，
  // 并延迟到服务端收尾完成后再失效会话/录制列表（契约 8.4）。断开瞬间
  // 服务端封盘+关行还在异步收尾（秒级），立即 refetch 拿回的仍是 active
  // 行，列表「进行中/录制中…」会与页头「已结束」矛盾残留 2-3 秒（p2
  // sprint 4 实测，与 RDP 同形态）。
  const handleSessionEnded = (sessionId: string) => {
    const endedAtIso = new Date().toISOString();
    queryClient.setQueryData<TerminalSession[]>(qk.termSessions({}), (previous) =>
      previous ? markSessionEnded(previous, sessionId, endedAtIso) : previous,
    );
    // fire-and-forget：页面卸载后 invalidate 只把 query 标记 stale（无
    // observer 不发请求），无害。
    window.setTimeout(() => {
      void queryClient.invalidateQueries({ queryKey: qk.termSessions({}) });
      void queryClient.invalidateQueries({ queryKey: qk.termRecordings });
    }, SESSION_END_REFETCH_DELAY_MS);
  };

  // 「新建会话」：同一服务器重建（服务端校验同服务器仅一个活动会话，
  // 旧会话已 closed 才会放行）；无目标服务器时回到表单。00017：请求不再
  // 携带 grant_id，服务端按「当前用户 + 服务器 + term 类型」查找有效授权。
  const handleNewSession = () => {
    setActive(null);
    if (effectiveServerId) {
      createMutation.mutate({ serverId: effectiveServerId });
    }
  };

  // 未手动选择时默认第一台可开终端的服务器（render 期派生，不经 effect）。
  const effectiveServerId =
    serverId ?? serversQuery.data?.find((server) => termChannelOf(server).ssh)?.id ?? null;
  const selectedServer = useMemo(
    () => serversQuery.data?.find((server) => server.id === effectiveServerId) ?? null,
    [serversQuery.data, effectiveServerId],
  );
  const selectedChannel = selectedServer ? termChannelOf(selectedServer) : null;
  // 已有该服务器的有效授权：申请前直接引导开会话，不让用户填完理由再吃 409。
  const hasGrantForSelected = hasGrantForServer(availableGrants, effectiveServerId, currentUserId);

  // p3 sprint 5：存在 Telnet 接入的网络设备时，卡片常驻一条说明——此前
  // 该场景只有下拉 disabled 项的 hover title（点击零反馈），选中态警告
  // Alert 因 disabled 不可选而不可达（死代码，已删除）。
  const telnetNotice = useMemo(() => telnetNetdevNotice(serversQuery.data), [serversQuery.data]);

  const serverOptions = useMemo(
    () =>
      (serversQuery.data ?? []).map((server) => {
        const channel = termChannelOf(server);
        const option = {
          value: server.id,
          label: termServerOptionLabel(server),
        };
        if (channel.ssh) {
          return option;
        }
        if (channel.netdev) {
          // 契约 2.8 约定 6：Telnet 接入的网络设备 v1 无终端桥，
          // 服务端 400 TERM_UNSUPPORTED——入口禁用并说明。
          return {
            ...option,
            disabled: true,
            title:
              'Telnet 接入的网络设备暂不支持交互终端（v1 无 telnet 终端桥）；命令执行请走对话或命令预览',
          };
        }
        return {
          ...option,
          disabled: true,
          title:
            '交互终端仅支持 SSH 通道：该服务器使用 WinRM 认证（password_ntlm/password_basic），无 PTY 语义',
        };
      }),
    [serversQuery.data],
  );

  const columns: TableColumnsType<TerminalSession> = [
    {
      title: '服务器',
      dataIndex: 'server_name',
      render: (name: string, session) => (
        <Space orientation="vertical" size={0}>
          <span className="opsmind-admin-cell-title">{name || '（已删除）'}</span>
          <span className="opsmind-admin-meta">
            {session.os === 'network'
              ? '网络设备 SSH'
              : session.os === 'windows'
                ? 'Windows OpenSSH'
                : 'Linux SSH'}{' '}
            · 由 {session.username} 发起
          </span>
        </Space>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 110,
      render: (status: string, session) =>
        status === 'active' ? (
          <Tag color="processing">进行中</Tag>
        ) : (
          <Tag>{session.has_recording ? '已录制' : '已结束'}</Tag>
        ),
    },
    {
      title: '尺寸',
      dataIndex: 'cols',
      width: 96,
      render: (_, session) => `${session.cols}×${session.rows}`,
    },
    {
      title: '时长',
      key: 'duration',
      width: 110,
      render: (_, session) => {
        const ms = sessionDuration(session);
        return ms === null ? '—' : formatDurationClock(ms);
      },
    },
    {
      title: '录制大小',
      dataIndex: 'bytes_written',
      width: 110,
      render: (bytes: number, session) =>
        session.status === 'active'
          ? '录制中…'
          : // 乐观结束行（BYTES_FINALIZING）：封盘未完成，真实大小未知——
            // 显示占位而非误导性的「0 B」（p2 sprint 5），延迟 invalidate
            // 拉回真实值后自然衔接。
            bytes === BYTES_FINALIZING
            ? '封盘中…'
            : formatBytes(bytes),
    },
    {
      title: '开始时间',
      dataIndex: 'started_at',
      width: 170,
      render: (value: string) => (
        <span className="opsmind-admin-meta">{formatDateTime(value)}</span>
      ),
    },
    {
      title: '操作',
      key: 'actions',
      width: 96,
      render: (_, session) =>
        session.status === 'active' ? (
          <Button
            type="link"
            size="small"
            icon={<PlayCircleOutlined />}
            onClick={() => setActive(session)}
          >
            接入
          </Button>
        ) : (
          <Typography.Text type="secondary">—</Typography.Text>
        ),
    },
  ];

  return (
    <div className="opsmind-admin-page">
      <PageHeader
        title="终端"
        description="堡垒机式交互终端（SSH 通道：Linux / Windows OpenSSH / 网络设备；全程录制，可在回放页重放）"
        extra={
          <Button
            icon={<ReloadOutlined />}
            onClick={() => {
              void queryClient.invalidateQueries({ queryKey: qk.termSessions({}) });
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

      <Card size="small" title="打开终端" style={{ marginBottom: 16 }}>
        <Flex vertical gap={8}>
          <Space wrap>
            <Select
              style={{ minWidth: 320 }}
              placeholder="选择服务器 / 网络设备"
              value={effectiveServerId ?? undefined}
              options={serverOptions}
              onChange={(value) => {
                setServerId(value ?? null);
                // L3（走查 low）：切换服务器后旧的开会话错误（对另一台服务器的
                // 403 等）不再适用，随切换清除。
                setCreateError(null);
              }}
              loading={serversQuery.isLoading}
              aria-label="选择服务器"
              // 关闭虚拟滚动：资产量级（个位~百台）无需虚拟化；虚拟列表只
              // 渲染可视区选项，DOM 缺失会让禁用项的 title 提示与无障碍/
              // E2E 对底部选项的定位失效（全量并行跑实测：10 台资产时末位
              // 选项不在 DOM）。
              virtual={false}
            />
            <Button
              type="primary"
              icon={<CodeOutlined />}
              loading={createMutation.isPending}
              disabled={!selectedServer || !selectedChannel?.ssh}
              onClick={() => effectiveServerId && createMutation.mutate({ serverId: effectiveServerId })}
            >
              打开终端
            </Button>
          </Space>
          {telnetNotice ? <Alert type="info" showIcon title={telnetNotice} /> : null}
          {selectedChannel?.ssh && selectedChannel.windows ? (
            <Alert
              type="info"
              showIcon
              title="Windows 服务器经 OpenSSH 通道提供交互终端，需服务器已安装内置 OpenSSH Server（Server 2019/Win10 1809+ 自带）。"
            />
          ) : null}
          {selectedChannel?.ssh && selectedChannel.netdev ? (
            <Alert
              type="info"
              showIcon
              title="网络设备经 SSH 通道提供交互式 CLI 终端（提示符驱动的行协议），全程录制；Telnet 接入的设备不支持终端。"
            />
          ) : null}
          {selectedServer && !selectedChannel?.ssh ? (
            <Alert
              type="warning"
              showIcon
              title="交互终端仅支持 SSH 通道：该服务器使用 WinRM 认证（NTLM/Basic），无 PTY 语义。"
            />
          ) : null}
          {/* L3（走查 low）：403 申请横幅只在「尚无本人有效授权」时显示——
              授权到达（轮询批准/列表出现本人授权）后旧错误已无意义。 */}
          {createError !== null && !hasGrantForSelected && !grantApproved ? (
            <Alert
              type="error"
              showIcon
              title={describeTermCreateFailure(createError)}
              action={
                createError.code === 'TERMINAL_APPROVAL_REQUIRED' ? (
                  <Button
                    size="small"
                    disabled={!effectiveServerId}
                    onClick={() => {
                      // 已有该服务器的有效授权（列表晚到）：直接引导开会话，
                      // 不让用户填完理由再吃 409。
                      if (hasGrantForSelected) {
                        message.info('你已有该服务器的终端授权，可直接打开终端会话。');
                        return;
                      }
                      setGrantError(null);
                      setGrantModalOpen(true);
                    }}
                  >
                    申请终端授权
                  </Button>
                ) : undefined
              }
            />
          ) : null}
          {grantApprovalId && grantQuery.data?.status === 'pending' ? (
            <Alert
              type="info"
              showIcon
              data-testid="term-grant-pending"
              title="终端授权申请审批中，批准后即可打开终端。"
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
              data-testid="term-grant-denied"
              title="终端授权申请未获批准，可重新申请。"
              description={grantQuery.data?.note ? `审批者备注：${grantQuery.data.note}` : undefined}
            />
          ) : null}
          {grantExpired ? (
            <Alert type="warning" showIcon title="终端授权申请已过期，请重新申请。" />
          ) : null}
          {grantApproved ? (
            <Alert
              type="success"
              showIcon
              data-testid="term-grant-approved"
              title="终端授权已批准，选中该服务器后点「打开终端」即可开会话。"
            />
          ) : null}
          {/* 第 2 轮走查（low）：已批准的授权在审批队列里不再可见，发起人侧
              需要明确入口。00017：授权长期有效直到撤销，不再有「尚未使用/
              到期」概念；申请前已有授权时直接引导开会话。 */}
          {availableGrants.length > 0 ? (
            <Alert
              type="success"
              showIcon
              data-testid="term-available-grants"
              title={`你有 ${availableGrants.length} 条已批准的终端授权`}
              description="授权经他人批准后长期有效，管理员可随时撤销；选中对应服务器后点「打开终端」即可开会话。"
            />
          ) : null}
          {hasGrantForSelected && selectedServer ? (
            <Alert
              type="info"
              showIcon
              data-testid="term-grant-held"
              title={`你已有「${selectedServer.name}」的终端授权，点「打开终端」直接开会话`}
            />
          ) : null}
        </Flex>
      </Card>

      <Modal
        title={selectedServer ? `申请终端授权：${selectedServer.name}` : '申请终端授权'}
        open={grantModalOpen}
        // L4（走查 low）：提交中禁止关闭（Esc/遮罩/取消均走 onCancel）——
        // 失败提示只显示在弹窗里，先关闭会丢错误反馈。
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
              placeholder="例如：排查 web-prod-01 上 nginx 502 报错，需要查看进程与日志"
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
          <TermLive
            key={active.id}
            session={active}
            onNewSession={handleNewSession}
            onSessionEnded={() => handleSessionEnded(active.id)}
          />
        </Card>
      ) : null}

      {/* 00017：管理员授权管理（权限 user:write；服务端同权限收敛）。全部
          用户的有效授权支持按发起人过滤与游标翻页，撤销即时断开该授权建立
          的活动会话——确认框必须把这一后果讲清楚。 */}
      {canManageGrants ? (
        <Card size="small" title="授权管理" style={{ marginBottom: 16 }}>
          <GrantAdminPanel kind="term" testId="term-grant-admin" />
        </Card>
      ) : null}

      <Card size="small" title="会话记录">
        {sessionsQuery.isLoading ? (
          <AdminLoading />
        ) : sessionsQuery.error ? (
          <QueryErrorState
            error={sessionsQuery.error}
            onRetry={() => void queryClient.invalidateQueries({ queryKey: qk.termSessions({}) })}
          />
        ) : (
          <Table
            rowKey="id"
            size="small"
            columns={columns}
            dataSource={sessionsQuery.data ?? []}
            pagination={{ pageSize: 10, hideOnSinglePage: true }}
            locale={{ emptyText: '暂无终端会话' }}
            // e2e/走查定位锚点：管理员在本页还有「授权管理」表格（行内同样
            // 出现服务器名），按服务器找会话行必须限定到本表格内部。
            data-testid="term-session-list"
          />
        )}
      </Card>
    </div>
  );
}
