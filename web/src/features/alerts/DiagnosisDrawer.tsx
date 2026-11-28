// M4 五期：AI 诊断会话抽屉（/alerts 页诊断入口，CONTRACT.md 8.7 告警页
// 「诊断报告入口」+ 2.10 告警→诊断→报告→修复走审批）。
// - 会话非终态（pending/diagnosing）3s 轮询至终态（8.4）。
// - 报告：summary/severity/root_cause/evidence 折叠/suggestions 列表
//   （RiskBadge + 「发起修复审批」——fix 端点要求逐字节等于建议之一，
//   创建 source=console 审批后在本抽屉内批准/拒绝 decide）。
// - awaiting_fix 状态提供「标记完成」（complete）。

import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { EditOutlined } from '@ant-design/icons';
import { Alert, Button, Collapse, Descriptions, Drawer, Space, Spin, Tag, Typography } from 'antd';
import { useState } from 'react';

import { api } from '../../api/client';
import { qk } from '../../api/queryKeys';
import type { components } from '../../api/schema';
import { QueryErrorState } from '../../components/admin/AdminStates';
import {
  ApiRequestError,
  describeFailure,
  failureFromError,
  toApiFailure,
  writeHeaders,
} from '../../components/admin/apiError';
import { formatDateTime } from '../../components/admin/format';
import { message } from '../../components/antdMessage';
import ApprovalCommandEditor from '../../components/ApprovalCommandEditor';
import RiskBadge from '../../components/RiskBadge';
import CodeBlock from '../../components/CodeBlock';
import { hasAnyPermission, PERMS } from '../../lib/rbacPermissions';
import { usePermissions } from '../auth/useMe';

import { describePhase5Failure, describeResultCode } from './phase5Codes';
import { useApprovalDecision } from '../auth/useApprovalDecision';
import {
  DIAGNOSIS_STATUS_COLOR,
  DIAGNOSIS_STATUS_LABELS,
  isDiagnosisActive,
} from './diagnosisStatus';

type DiagnosisSession = components['schemas']['DiagnosisSession'];
type Approval = components['schemas']['Approval'];
type ApprovalExecution = components['schemas']['ApprovalExecution'];
type FixSuggestion = components['schemas']['FixSuggestion'];
type DiagnosisEvidence = components['schemas']['DiagnosisEvidence'];

/**
 * decide/直执行共用的 execution 结果提示（五期 sprint 3 起 exit 非 0 用
 * warning——此前一律 success 绿色会把执行失败说成成功）。
 */
function executionNotice(execution: ApprovalExecution): {
  kind: 'success' | 'warning';
  text: string;
} {
  const exitText =
    execution.exit_code === 0
      ? '执行成功'
      : `退出码 ${execution.exit_code}${execution.error_code ? `（${describeResultCode(execution.error_code) || execution.error_code}）` : ''}`;
  return execution.exit_code === 0
    ? { kind: 'success', text: `修复命令已执行：${exitText}` }
    : { kind: 'warning', text: `修复命令执行失败：${exitText}` };
}

export interface DiagnosisDrawerProps {
  open: boolean;
  sessionId: string | null;
  onClose: () => void;
}

export default function DiagnosisDrawer({ open, sessionId, onClose }: DiagnosisDrawerProps) {
  const queryClient = useQueryClient();
  // fix 创建的审批（source=console），在本抽屉内 decide。
  const [pendingApproval, setPendingApproval] = useState<Approval | null>(null);

  const sessionQuery = useQuery({
    queryKey: qk.diagnosisSession(sessionId ?? ''),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/diagnosis/sessions/{id}', {
        params: { path: { id: sessionId ?? '' } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    enabled: open && sessionId !== null,
    refetchInterval: (query) => {
      const status = query.state.data?.status;
      return status && isDiagnosisActive(status) ? 3_000 : false;
    },
  });

  // 打开时恢复该服务器挂起的 console 审批（五期评审发现：pendingApproval
  // 只存内存态，关闭抽屉/刷新后 decide 入口丢失，120s TTL 后静默过期——
  // 从审批列表找回 pending 的 console 审批按 server_id 匹配恢复）。
  const session = sessionQuery.data;
  // 审批减负批：审批列表需要 approval:read（审批者/管理员）；运维工程师
  // 没有该权限，此前无条件轮询每次都是 403 且写一条 authz.denied 审计。
  // 无权限时改走单条读取（GET /api/approvals/{id}——发起人对自己创建的
  // 审批有读取例外）跟踪 fix 响应返回的那条审批状态；刷新后 id 丢失则
  // 只保留内存态（TTL 到期自然过期，不再打列表）。
  const permissions = usePermissions();
  const canReadApprovals = hasAnyPermission(permissions, [PERMS.approvalsRead]);
  const pendingApprovalsQuery = useQuery({
    queryKey: qk.pendingApprovals({ status: 'pending', limit: 50 }),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/approvals', {
        params: { query: { status: 'pending', limit: 50 } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
    enabled: open && canReadApprovals && sessionQuery.data?.status === 'awaiting_fix',
    refetchInterval: 10_000,
  });
  // 审批减负批（L3）：内存里有 pending 的 fix 审批时按 id 单条轮询（与
  // 列表轮询同频 10s），他人批准/拒绝后把最新状态回填内存态。此前只对
  // 「没有 approval:read 的发起人」启用——管理员/审批者自己发起修复时
  // 内存态一直是「待审批」，他人处理结果无处展示。发起人对自己的审批有
  // 读取例外（GET /api/approvals/{id}），所有发起人都可安全轮询。
  const fixApprovalId = pendingApproval?.status === 'pending' ? pendingApproval.id : null;
  const fixApprovalQuery = useQuery({
    queryKey: qk.approval(fixApprovalId ?? ''),
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/approvals/{id}', {
        params: { path: { id: fixApprovalId ?? '' } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    enabled: open && fixApprovalId !== null,
    refetchInterval: (query) => (query.state.data?.status === 'pending' ? 10_000 : false),
  });
  const polledFixApproval = fixApprovalQuery.data;
  // 渲染期派生（不用 effect setState——react-hooks/set-state-in-effect）：
  // 轮询到非 pending 终态时以服务端状态覆盖内存态；只覆盖仍处等待的同一
  // 条审批（decide 成功后 state 已清空，不覆盖）。
  const resolvedFixApproval: Approval | null =
    polledFixApproval !== undefined &&
    polledFixApproval.status !== 'pending' &&
    pendingApproval?.id === polledFixApproval.id &&
    pendingApproval.status === 'pending'
      ? polledFixApproval
      : pendingApproval;
  // 恢复逻辑改为渲染期派生：内存态优先；否则从审批列表找回该服务器
  // pending 的 console 审批（关闭抽屉/刷新后 decide 入口不丢失）。
  const serverID = session?.server_id ?? null;
  const effectiveApproval: Approval | null =
    resolvedFixApproval ??
    (serverID === null
      ? null
      : (pendingApprovalsQuery.data?.find(
          (approval) => approval.source === 'console' && approval.server_id === serverID,
        ) ?? null));

  function invalidate(): void {
    if (sessionId) {
      void queryClient.invalidateQueries({ queryKey: qk.diagnosisSession(sessionId) });
    }
    void queryClient.invalidateQueries({ queryKey: qk.diagnosisSessions({}) });
  }

  const fixMutation = useMutation({
    mutationFn: async (command: string) => {
      const { data, error, response } = await api.POST('/api/diagnosis/sessions/{id}/fix', {
        params: { header: writeHeaders(), path: { id: sessionId ?? '' } },
        body: { command },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: (data) => {
      // 双保险剥包（五期 sprint 3）：契约 200 直返 Approval，但旧后端/
      // 网关缓存可能仍包 {approval, diagnosis_id} wrapper——历史上前端
      // 把 wrapper 整体当 Approval 存入，.id/.command 全 undefined，首点
      // decide 打到字面模板 URL 500 且命令区空白。
      // 审批减负批（M3）：六期统一 wrapper 里 approval=null 表示门限判定
      // 直执行（execution 非空；none/high 档需审批建议或 standard 档只读
      // 建议）——旧 `?? data` 回退会把整个响应对象当 Approval 存入待审批
      // 状态，随后终态提示渲染出「修复审批已过期，命令未执行」。带
      // approval 键的响应以键值为准；无键的五期裸 Approval 才按审批兜底。
      const raw = data as Partial<
        Pick<components['schemas']['DiagnosisFixResult'], 'approval' | 'execution'>
      > &
        Partial<Approval>;
      const approval: Approval | null = 'approval' in raw
        ? (raw.approval ?? null)
        : (raw as Approval);
      if (approval) {
        message.success('已创建修复审批，请批准或拒绝');
        setPendingApproval(approval);
        invalidate();
        return;
      }
      // 直执行分支：无审批对象，按 execution 如实展示（不再宣称「已创建
      // 修复审批」）。
      const execution = raw.execution ?? null;
      if (execution) {
        const notice = executionNotice(execution);
        if (notice.kind === 'success') {
          message.success(notice.text);
        } else {
          message.warning(notice.text);
        }
      } else {
        message.info('修复命令已提交服务端执行，结果以服务器状态为准');
      }
      invalidate();
    },
    onError: (error) => {
      message.error(describePhase5Failure(failureFromError(error)));
    },
  });

  const decideMutation = useMutation({
    mutationFn: async (input: { approvalId: string; decision: 'approve' | 'deny' }) => {
      const { data, error, response } = await api.POST('/api/approvals/{id}/decide', {
        params: { header: writeHeaders(), path: { id: input.approvalId } },
        // 00012：decide 只允许 decision/note；审批时不得改写命令。
        body: { decision: input.decision },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: (result) => {
      const execution = result?.execution ?? null;
      if (execution) {
        // 五期 sprint 3：退出码非 0 = 命令执行失败（如 SSH 不可达退出码
        // 255），warning 色而非 success——语义不再误导用户以为成功。
        const notice = executionNotice(execution);
        if (notice.kind === 'success') {
          message.success(notice.text);
        } else {
          message.warning(notice.text);
        }
      } else {
        message.success('审批已更新');
      }
      setPendingApproval(null);
      invalidate();
    },
    onError: (error) => {
      message.error(describeFailure(failureFromError(error)));
    },
  });

  const completeMutation = useMutation({
    mutationFn: async () => {
      const { data, error, response } = await api.POST('/api/diagnosis/sessions/{id}/complete', {
        params: { header: writeHeaders(), path: { id: sessionId ?? '' } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
    onSuccess: () => {
      message.success('诊断会话已标记完成');
      invalidate();
    },
    onError: (error) => {
      message.error(describePhase5Failure(failureFromError(error)));
    },
  });

  return (
    <Drawer
      title="AI 诊断"
      open={open}
      onClose={() => {
        setPendingApproval(null);
        onClose();
      }}
      size={640}
      destroyOnHidden
    >
      {sessionQuery.isLoading ? (
        <div style={{ textAlign: 'center', padding: 32 }}>
          <Spin />
        </div>
      ) : sessionQuery.isError ? (
        <QueryErrorState
          error={sessionQuery.error}
          onRetry={() => {
            void sessionQuery.refetch();
          }}
        />
      ) : session ? (
        <DiagnosisBody
          session={session}
          pendingApproval={effectiveApproval}
          fixPending={fixMutation.isPending}
          decidePending={decideMutation.isPending}
          completePending={completeMutation.isPending}
          onFix={(command) => {
            fixMutation.mutate(command);
          }}
          onDecide={(decision) => {
            // .id 防御：审批对象若缺 id（异常数据），decide 会打到字面
            // 模板 URL 500——不触发而非报错。
            if (effectiveApproval?.id) {
              decideMutation.mutate({ approvalId: effectiveApproval.id, decision });
            }
          }}
          onComplete={() => {
            completeMutation.mutate();
          }}
        />
      ) : null}
    </Drawer>
  );
}

interface DiagnosisBodyProps {
  session: DiagnosisSession;
  pendingApproval: Approval | null;
  fixPending: boolean;
  decidePending: boolean;
  completePending: boolean;
  onFix: (command: string) => void;
  onDecide: (decision: 'approve' | 'deny') => void;
  onComplete: () => void;
}

function DiagnosisBody({
  session,
  pendingApproval,
  fixPending,
  decidePending,
  completePending,
  onFix,
  onDecide,
  onComplete,
}: DiagnosisBodyProps) {
  const report = session.report;
  // RBAC 00012 / 第 7 轮走查 medium：修复审批可能与发起人相同（自审）或
  // 当前账号无 approval:decide。两种情况下都不渲染批准/拒绝，避免点击后
  // 才拿到 403。
  const decisionState = useApprovalDecision({
    status: pendingApproval?.status ?? 'expired',
    requestedBy: pendingApproval?.requested_by ?? '',
  });
  const canApprove = decisionState === 'actions';
  // 审批减负批：fix 端点权限从 exec:read 收紧为 exec:write（后端同批）——
  // 无写权限的账号（如纯只读角色）不再渲染一个点击后必然 403 的按钮。
  const canFix = hasAnyPermission(usePermissions(), [PERMS.execWrite]);
  // 六期打磨 sprint 3：修复批审批的命令查看态（审批时禁止改写）。
  const [editing, setEditing] = useState(false);
  return (
    <Space orientation="vertical" size={16} style={{ width: '100%' }}>
      <Descriptions size="small" column={2} bordered>
        <Descriptions.Item label="服务器" span={1}>
          {session.server_name || session.server_id.slice(0, 8)}
        </Descriptions.Item>
        <Descriptions.Item label="状态" span={1}>
          <Tag color={DIAGNOSIS_STATUS_COLOR[session.status] ?? 'default'}>
            {DIAGNOSIS_STATUS_LABELS[session.status] ?? session.status}
          </Tag>
        </Descriptions.Item>
        <Descriptions.Item label="开始时间" span={1}>
          {formatDateTime(session.started_at ?? session.created_at)}
        </Descriptions.Item>
        <Descriptions.Item label="触发来源" span={1}>
          {session.trigger === 'alert'
            ? '告警自动'
            : session.trigger === 'manual'
              ? '手动'
              : '对话'}
        </Descriptions.Item>
      </Descriptions>

      {session.error_code ? (
        <Alert
          type="error"
          showIcon
          title={describePhase5Failure({
            code: session.error_code,
            message: session.error_code,
            requestId: '',
            details: null,
            status: null,
          })}
        />
      ) : null}

      {isDiagnosisActive(session.status) ? (
        <Alert
          type="info"
          showIcon
          title="AI 正在采集证据并生成诊断报告……"
          description="诊断引擎在独立会话内执行安全采集命令（仅 safe 级别），完成后自动展示报告。"
        />
      ) : null}

      {report ? (
        <ReportView report={report} fixPending={fixPending} canFix={canFix} onFix={onFix} />
      ) : null}

      {pendingApproval && pendingApproval.status !== 'pending' ? (
        // 审批减负批：发起人靠单条轮询跟踪 fix 审批的终态——他人批准即
        // 服务端执行、拒绝/过期不再执行。此前这些状态没有展示位，等待
        // 文案会一直挂着。审批减负批（H2）：approved 的轮询回执不携带
        // execution（后端执行失败不回滚审批状态，结果只在 decide 响应
        // 里）——不得用成功色宣称「服务端已执行」，改为中性口径如实
        // 说明，执行结果以服务器状态为准。
        <Alert
          type={
            pendingApproval.status === 'denied'
              ? 'warning'
              : 'info'
          }
          showIcon
          title={
            pendingApproval.status === 'approved'
              ? '修复命令已被批准，服务端已尝试执行；执行结果请以服务器状态为准'
              : pendingApproval.status === 'denied'
                ? '修复审批已被拒绝，命令未执行'
                : '修复审批已过期，命令未执行'
          }
          description={
            <div>
              <Typography.Paragraph style={{ marginBottom: 8 }}>
                <span className="opsmind-admin-mono">{pendingApproval.command}</span>
              </Typography.Paragraph>
              {pendingApproval.note !== '' ? (
                <Typography.Text type="secondary">
                  审批备注：{pendingApproval.note}
                </Typography.Text>
              ) : null}
            </div>
          }
        />
      ) : null}

      {pendingApproval && pendingApproval.status === 'pending' ? (
        <Alert
          type="warning"
          showIcon
          title="待审批的修复命令"
          description={
            <div>
              <Typography.Paragraph style={{ marginBottom: 8 }}>
                <span className="opsmind-admin-mono">{pendingApproval.command}</span>
              </Typography.Paragraph>
              <Space wrap>
                <RiskBadge level={pendingApproval.risk_level} />
                {canApprove ? (
                  <>
                    <Button
                      size="small"
                      type="primary"
                      loading={decidePending}
                      onClick={() => {
                        onDecide('approve');
                      }}
                    >
                      批准执行
                    </Button>
                    <Button
                      size="small"
                      danger
                      loading={decidePending}
                      onClick={() => {
                        onDecide('deny');
                      }}
                    >
                      拒绝
                    </Button>
                  </>
                ) : editing ? null : (
                  <Typography.Text type="secondary">
                    等待审批者处理
                    {decisionState === 'self'
                      ? '（不能审批自己发起的请求）'
                      : '（当前账号没有审批权限）'}
                  </Typography.Text>
                )}
                {/* 六期打磨 sprint 3（走查 medium）：诊断修复审批此前只能
                    批准/拒绝，六期改写能力只在对话审批卡可用。编辑态复用
                    ApprovalCommandEditor（同一套校验/预览/请求体构造）。 */}
                <Button
                  size="small"
                  icon={<EditOutlined />}
                  disabled={decidePending}
                  onClick={() => setEditing((value) => !value)}
                >
                  {editing ? '关闭命令' : '查看命令'}
                </Button>
              </Space>
              {editing ? (
                <div style={{ marginTop: 8 }}>
                  <ApprovalCommandEditor
                    command={pendingApproval.command}
                    riskLevel={pendingApproval.risk_level}
                    serverId={pendingApproval.server_id}
                    pending={decidePending}
                    canApprove={canApprove}
                    onSubmit={() => {
                      onDecide('approve');
                    }}
                  />
                </div>
              ) : null}
            </div>
          }
        />
      ) : null}

      {session.status === 'awaiting_fix' ? (
        <Button type="primary" loading={completePending} onClick={onComplete} block>
          标记处理完成（不再修复）
        </Button>
      ) : null}
    </Space>
  );
}

function ReportView({
  report,
  fixPending,
  canFix,
  onFix,
}: {
  report: NonNullable<DiagnosisSession['report']>;
  fixPending: boolean;
  /** fix 端点要求 exec:write（后端同批收紧）；无写权限时禁用入口。 */
  canFix: boolean;
  onFix: (command: string) => void;
}) {
  const severityColor: Record<string, string> = {
    critical: 'red',
    warning: 'gold',
    info: 'blue',
  };
  return (
    <>
      <Descriptions size="small" column={3} bordered>
        <Descriptions.Item label="严重度" span={1}>
          <Tag color={severityColor[report.severity] ?? 'default'}>{report.severity}</Tag>
        </Descriptions.Item>
        <Descriptions.Item label="置信度" span={1}>
          {report.confidence === 'high' ? '高' : report.confidence === 'medium' ? '中' : '低'}
        </Descriptions.Item>
        <Descriptions.Item label="建议数" span={1}>
          {report.suggestions.length}
        </Descriptions.Item>
      </Descriptions>
      <Typography.Paragraph>{report.summary}</Typography.Paragraph>
      {report.root_cause ? (
        <>
          <Typography.Title level={5} style={{ marginBottom: 8 }}>
            原因分析
          </Typography.Title>
          <Typography.Paragraph type="secondary">{report.root_cause}</Typography.Paragraph>
        </>
      ) : null}
      {report.evidence.length > 0 ? (
        <Collapse
          items={report.evidence.map((evidence: DiagnosisEvidence, index: number) => ({
            key: index,
            label: `证据 ${index + 1}：${evidence.source}${evidence.note ? ` · ${evidence.note}` : ''}`,
            children: (
              <Space orientation="vertical" size={4} style={{ width: '100%' }}>
                {evidence.command ? (
                  <Typography.Text code>{evidence.command}</Typography.Text>
                ) : null}
                <Typography.Paragraph style={{ whiteSpace: 'pre-wrap', marginBottom: 0 }}>
                  {evidence.output_excerpt}
                </Typography.Paragraph>
              </Space>
            ),
          }))}
        />
      ) : null}
      {report.suggestions.length > 0 ? (
        <>
          <Typography.Title level={5} style={{ marginBottom: 8 }}>
            修复建议
          </Typography.Title>
          <Space orientation="vertical" size={8} style={{ width: '100%' }}>
            {report.suggestions.map((suggestion: FixSuggestion) => (
              <div
                key={suggestion.command}
                style={{
                  border: '1px solid var(--color-border-subtle)',
                  borderRadius: 8,
                  padding: '8px 12px',
                }}
              >
                <Space orientation="vertical" size={4} style={{ width: '100%' }}>
                  <CodeBlock language="bash" code={suggestion.command} closed />
                  <Space size={8} wrap>
                    <RiskBadge level={suggestion.risk_level} />
                    <Typography.Text type="secondary">{suggestion.reason}</Typography.Text>
                    <Button
                      size="small"
                      type="primary"
                      loading={fixPending}
                      disabled={!canFix}
                      title={canFix ? undefined : '需要命令执行权限（exec:write）'}
                      onClick={() => {
                        onFix(suggestion.command);
                      }}
                    >
                      执行（需审批）
                    </Button>
                  </Space>
                </Space>
              </div>
            ))}
          </Space>
        </>
      ) : null}
    </>
  );
}
