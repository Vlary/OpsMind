// F1：终端/RDP 授权管理面板（00017）。
//
// 管理员（user:write）在终端页/桌面页查看全部用户的有效授权（用户、服务器、
// 类型、批准时间），支持按发起人过滤（requested_by 走用户下拉——后端要求
// 该参数为 UUID，自由文本会 400 VALIDATION_FAILED，走查 high）与游标翻页
// （cursor，分页模式对齐 AuditPage 的 cursors 数组）；每条带「撤销」——
// 撤销即时断开该授权建立的活动会话（契约 8.x：DELETE /api/term|rdp/grants/{id}），
// 确认框必须把这一后果讲清楚，撤销成功后一并失效会话列表（被断开的会话
// 不能残留「进行中」，走查 low）。非管理员不渲染本面板（TermPage/RdpPage
// 按权限收敛）。

import { DeleteOutlined, ReloadOutlined } from '@ant-design/icons';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Button, Flex, Popconfirm, Select, Space, Table, Typography } from 'antd';
import type { TableColumnsType } from 'antd';
import { useState } from 'react';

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
} from '../../components/admin/apiError';
import { formatDateTime } from '../../components/admin/format';
import {
  grantKindLabel,
  revokeGrant,
  type GrantKind,
} from './grantFlow';

type GrantApproval = components['schemas']['Approval'];
type UserRow = components['schemas']['User'];

interface GrantAdminPanelProps {
  kind: GrantKind;
  /** e2e/走查定位锚点（外层 Card 已有 title，这里挂在面板内容上）。 */
  testId?: string;
}

export default function GrantAdminPanel({ kind, testId }: GrantAdminPanelProps) {
  const queryClient = useQueryClient();
  // 「按用户过滤」必须给 UUID（后端校验 requested_by 为 uuid，否则 400）。
  // 管理员有 user:read，这里读用户列表做成下拉，按展示名/用户名搜索，
  // 选中后以该用户的 id 作为 requested_by。
  const [requestedBy, setRequestedBy] = useState('');
  // 游标翻页（requested_at|id）：每页游标记录在数组里，「上一页」回退
  // pageIndex 即可，与审计页同一模式。
  const [cursors, setCursors] = useState<Array<string | undefined>>([undefined]);
  const [pageIndex, setPageIndex] = useState(0);
  const cursor = cursors[pageIndex];
  const kindKey = kind; // queryKey 前缀：term / rdp（发起人视图各用一份缓存）。

  const usersQuery = useQuery({
    queryKey: qk.users,
    queryFn: async () => {
      const { data, error, response } = await api.GET('/api/users', {
        params: { query: { limit: 200 } },
      });
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data?.items ?? [];
    },
  });

  const grantsQuery = useQuery({
    queryKey: [kindKey, 'admin-grants', requestedBy, cursor ?? ''],
    queryFn: async () => {
      const { data, error, response } = await api.GET(
        kind === 'rdp' ? '/api/rdp/grants' : '/api/term/grants',
        {
          params: {
            query: {
              ...(requestedBy !== '' ? { requested_by: requestedBy } : {}),
              ...(cursor ? { cursor } : {}),
            },
          },
        },
      );
      if (error) {
        throw new ApiRequestError(toApiFailure(error, response));
      }
      return data;
    },
  });

  const revokeMutation = useMutation({
    mutationFn: (approvalId: string) => revokeGrant(kind, approvalId),
    onSuccess: () => {
      message.success('授权已撤销；由该授权建立的活动会话已被断开。');
      void queryClient.invalidateQueries({ queryKey: [kindKey, 'admin-grants'] });
      // 发起人视图可能包含管理员自己的授权，一并失效。
      void queryClient.invalidateQueries({ queryKey: [kindKey, 'available-grants'] });
      // 撤销即时断开活动会话（契约 12.3 第 19 条）：会话列表同步失效，
      // 否则管理员看到的被断开会话残留「进行中」。
      void queryClient.invalidateQueries({ queryKey: qk.termSessions({}) });
      void queryClient.invalidateQueries({ queryKey: qk.rdpSessions({}) });
    },
    onError: (error) => {
      const failure = failureFromError(error);
      // 404：行不存在、尚未批准、已撤销或类型不匹配（契约不区分），给出
      // 可操作文案而不是通用「资源不存在」。
      message.error(
        failure.status === 404 ? '授权不存在或已撤销，列表将自动刷新。' : describeFailure(failure),
      );
      void queryClient.invalidateQueries({ queryKey: [kindKey, 'admin-grants'] });
    },
  });

  const records = grantsQuery.data?.items ?? [];
  const total = grantsQuery.data?.total ?? 0;
  const nextCursor = grantsQuery.data?.next_cursor ?? null;

  const goNext = () => {
    if (nextCursor === null) {
      return;
    }
    setCursors([...cursors.slice(0, pageIndex + 1), nextCursor]);
    setPageIndex(pageIndex + 1);
  };

  const goPrevious = () => {
    setPageIndex(Math.max(0, pageIndex - 1));
  };

  const resetPaging = () => {
    setCursors([undefined]);
    setPageIndex(0);
  };

  const columns: TableColumnsType<GrantApproval> = [
    {
      title: '用户',
      dataIndex: 'requested_by_name',
      width: 160,
      render: (name: string, grant) => (
        <Space size={0} orientation="vertical">
          <span>{name || grant.requested_by}</span>
          {/* 申请理由（建议走查）：超长截断 + 悬浮显示全文。 */}
          <Typography.Text className="opsmind-admin-meta" ellipsis={{ tooltip: grant.reason }}>
            {grant.reason}
          </Typography.Text>
        </Space>
      ),
    },
    {
      title: '服务器',
      dataIndex: 'server_name',
      width: 160,
      render: (name: string) => name || '（已删除）',
    },
    {
      title: '类型',
      dataIndex: 'grant_kind',
      width: 90,
      render: (value: string | null | undefined) => grantKindLabel(value),
    },
    {
      title: '批准时间',
      dataIndex: 'decided_at',
      width: 170,
      render: (value: string) => (
        <span className="opsmind-admin-meta">{value ? formatDateTime(value) : '—'}</span>
      ),
    },
    {
      title: '操作',
      key: 'actions',
      width: 110,
      // 列表只返回有效授权（撤销后该行随即从列表消失），不设「已撤销」死分支。
      render: (_, grant) => (
        <Popconfirm
          title="撤销该授权？"
          description={`撤销后 ${grant.requested_by_name || '该用户'} 将立即失去${grantKindLabel(grant.grant_kind)}授权；由该授权建立的活动会话会被立即断开。`}
          okText="撤销"
          okButtonProps={{ danger: true }}
          onConfirm={() => revokeMutation.mutate(grant.id)}
        >
          <Button
            danger
            size="small"
            icon={<DeleteOutlined />}
            loading={revokeMutation.isPending && revokeMutation.variables === grant.id}
          >
            撤销
          </Button>
        </Popconfirm>
      ),
    },
  ];

  return (
    <div data-testid={testId}>
      <Flex wrap gap={12} align="center" style={{ marginBottom: 12 }}>
        {/* 按用户过滤（走查 high）：requested_by 后端要求 UUID，此前把自由
            文本直接塞给该参数必 400 VALIDATION_FAILED；改为用户下拉，选中
            后以用户 id 过滤，输入按展示名/用户名模糊匹配。 */}
        <Select
          style={{ minWidth: 240 }}
          allowClear
          showSearch
          value={requestedBy === '' ? undefined : requestedBy}
          placeholder="按用户过滤（留空显示全部）"
          aria-label="按用户过滤授权"
          loading={usersQuery.isLoading}
          options={(usersQuery.data ?? []).map((user: UserRow) => ({
            value: user.id,
            label: user.display_name ? `${user.display_name}（${user.username}）` : user.username,
            // filterOption 的搜索域：展示名 + 用户名都命中。
            searchText: `${user.display_name} ${user.username}`.toLowerCase(),
          }))}
          filterOption={(input, option) =>
            typeof option?.searchText === 'string' && option.searchText.includes(input.toLowerCase())
          }
          onChange={(value) => {
            setRequestedBy(value ?? '');
            resetPaging();
          }}
        />
        <Button
          icon={<ReloadOutlined />}
          loading={grantsQuery.isFetching}
          onClick={() => void grantsQuery.refetch()}
        >
          刷新
        </Button>
        <Typography.Text type="secondary">共 {total} 条有效授权</Typography.Text>
      </Flex>

      {grantsQuery.isPending ? (
        <AdminLoading />
      ) : grantsQuery.isError ? (
        <QueryErrorState
          error={grantsQuery.error}
          onRetry={() => void grantsQuery.refetch()}
        />
      ) : (
        <>
          <Table<GrantApproval>
            rowKey="id"
            size="small"
            columns={columns}
            dataSource={records}
            pagination={false}
            locale={{ emptyText: '暂无有效授权' }}
          />
          <Flex justify="space-between" align="center" style={{ marginTop: 12 }} wrap>
            <Typography.Text type="secondary">
              {nextCursor === null ? '已到最后一页' : '还有更多'} · 第 {pageIndex + 1} 页
            </Typography.Text>
            <Space>
              <Button disabled={pageIndex === 0} onClick={goPrevious}>
                上一页
              </Button>
              <Button disabled={nextCursor === null} onClick={goNext}>
                下一页
              </Button>
            </Space>
          </Flex>
        </>
      )}
    </div>
  );
}
