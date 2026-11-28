import {
  BellOutlined,
  DesktopOutlined,
  KeyOutlined,
  LogoutOutlined,
  MenuOutlined,
  MoonOutlined,
  SunOutlined,
  UserOutlined,
} from '@ant-design/icons';
import { useQueryClient } from '@tanstack/react-query';
import {
  Avatar,
  Button,
  ConfigProvider,
  Drawer,
  Dropdown,
  Grid,
  Layout,
  Menu,
  Result,
  Segmented,
  Space,
  Tag,
  Typography,
} from 'antd';
import { useCallback, useState } from 'react';
import { Outlet, useLocation, useNavigate } from 'react-router-dom';

import { themeConfig } from '../styles/theme';
import { useTheme, type ThemePreference } from '../styles/themePreference';
import BrandMark from './BrandMark';
import { NAV_ITEMS } from './navItems';

import { api } from '../api/client';
import { message } from './antdMessage';
import ChangePasswordModal from '../features/auth/ChangePasswordModal';
import { useMe } from '../features/auth/useMe';
import { useApprovalNotifications } from '../features/approvals/useApprovalNotifications';
import { filterNavItems } from '../lib/rbac';
import { hasAnyPermission, PERMS, roleLabel, roleTagColor } from '../lib/rbacPermissions';
import { clearStoredGrantAnchors } from '../features/term/grantFlow';
import { useUIStore } from '../stores/uiStore';

function selectedKey(pathname: string): string {
  // 契约 8.3.10：导航项单一来源 NAV_ITEMS（components/navItems.ts）。
  const hit = NAV_ITEMS.find(
    (item) => pathname === item.key || pathname.startsWith(`${item.key}/`),
  );
  return hit?.key ?? '/chat';
}

function isChatPath(pathname: string): boolean {
  return pathname === '/chat' || pathname.startsWith('/c/');
}

/**
 * 回放页（八期 FE-R）：与对话页同为「两栏各自滚动」的固定高布局。
 *
 * `.app-content` 默认 `padding:24px + overflow:auto`——右栏虚拟滚动容器
 * 的 `flex:1` 在可滚动的父级里拿不到确定高度，20000 步时整页会被撑成
 * 数万像素。回放页改用 `app-content--replay`（overflow:hidden + 纵向
 * flex），列表高度 = 视口 - 控制条（契约 8.7 ⑦）。
 */
function isReplayPath(pathname: string): boolean {
  return pathname === '/replays' || pathname.startsWith('/replays/');
}

/**
 * 侧栏折叠条高度（antd Layout.Sider 的 `.ant-layout-sider-trigger`）。
 *
 * antd token：`triggerHeight = controlHeightLG(45) + marginXXS(8)*2 = 53`。
 * 该值为 antd 内部派生 token，写死 53 是为了给菜单留出底部内边距——实测
 * 1366×768 下折叠条 top=715、高 53，正好压住滚到底的末菜单项（六期打磨
 * sprint 4 走查）。若升级 antd 改变了 trigger 高度，这里需要同步。
 */
const SIDER_TRIGGER_HEIGHT = 53;

/**
 * 顶栏主题三态切换（CONTRACT.md 8.3.12）。
 *
 * 位置：`flex:1` 占位与用户菜单 `Dropdown` 之间。控件本身不带色值——
 * Segmented 的底/边/文字全部来自 `themeConfig(mode)` 的 token。
 * `aria-label` 供读屏识别整组控件，每项 `title` 给出悬停说明。
 *
 * 窄屏（< md）只保留图标：三态带文字时实测 360/375/390 下顶栏被挤爆
 * ——品牌名折成单字竖排、header `scrollHeight` 216 vs `clientHeight` 47、
 * 375 下用户名按钮右溢 6px（七期走查）。图标态宽度约 96px，配合
 * `compact` 下的品牌文字隐藏，顶栏回到单行。可访问名由 `title` 与
 * `aria-label` 双份保证（图标本身无文字）。
 */
function ThemeSwitcher({ compact = false }: { compact?: boolean }) {
  const { preference, setMode } = useTheme();
  if (compact) {
    return (
      <Segmented<ThemePreference>
        aria-label="主题"
        size="small"
        value={preference}
        onChange={(value) => setMode(value)}
        options={[
          { value: 'light', icon: <SunOutlined aria-label="浅色" />, title: '浅色主题' },
          { value: 'dark', icon: <MoonOutlined aria-label="深色" />, title: '深色主题' },
          {
            value: 'system',
            icon: <DesktopOutlined aria-label="跟随系统" />,
            title: '跟随系统明暗设置',
          },
        ]}
      />
    );
  }
  return (
    <Segmented<ThemePreference>
      aria-label="主题"
      size="small"
      value={preference}
      onChange={(value) => setMode(value)}
      options={[
        { value: 'light', label: '浅色', title: '浅色主题' },
        { value: 'dark', label: '深色', title: '深色主题' },
        { value: 'system', label: '跟随系统', title: '跟随系统明暗设置' },
      ]}
    />
  );
}

export default function AppShell() {
  const navigate = useNavigate();
  const location = useLocation();
  const queryClient = useQueryClient();
  const screens = Grid.useBreakpoint();
  const isMobile = screens.md === false;
  const collapsed = useUIStore((state) => state.sidebarCollapsed);
  const setSidebarCollapsed = useUIStore((state) => state.setSidebarCollapsed);
  const mobileNavOpen = useUIStore((state) => state.mobileNavOpen);
  const setMobileNavOpen = useUIStore((state) => state.setMobileNavOpen);
  // 契约 8.3.12：生效主题 → antd ThemeConfig / Menu theme / Drawer 背景同源。
  const { resolved: theme } = useTheme();
  const [loggingOut, setLoggingOut] = useState(false);
  const [passwordModalOpen, setPasswordModalOpen] = useState(false);

  // qk.me() 缓存完整 MeResponse（user + permissions，00012 RBAC）。
  const meQuery = useMe();
  // 00012：must_change_password 会话在服务端被限制为只能访问
  // me/logout/change-password；前端也必须消费该状态，否则用户会
  // 看到满屏 403 却不知道原因（评审 medium）。
  const mustChangePassword = meQuery.data?.user.must_change_password === true;
  const permissions = meQuery.data?.permissions ?? [];
  const role = meQuery.data?.user.role;
  // 角色感知导航：未授权的入口不渲染（服务端仍是唯一授权点）。
  const visibleNav = filterNavItems(NAV_ITEMS, permissions);

  // 审批减负批：有 approval:decide 的用户不在审批页时由外壳层轻量轮询
  // 最新待审批并发浏览器通知（开关持久化在 localStorage，默认关）。审批页
  // 内已有更高频轮询，进入 /approvals 时本查询停用避免重复请求。
  const isApprovalsPath =
    location.pathname === '/approvals' || location.pathname.startsWith('/approvals/');
  const approvalNotify = useApprovalNotifications({ active: !isApprovalsPath });
  const canDecide = hasAnyPermission(permissions, [PERMS.approvalsDecide]);

  const handleLogout = useCallback(async () => {
    setLoggingOut(true);
    try {
      await api.POST('/api/auth/logout', {
        params: { header: { Origin: window.location.origin } },
      });
    } finally {
      // M4：登出即清除本标签页的授权申请锚点（sessionStorage 不随登出自清），
      // 同一标签页换人登录后不会把上一人的申请状态当成自己的展示。
      clearStoredGrantAnchors();
      queryClient.clear();
      setLoggingOut(false);
      navigate('/login', { replace: true });
    }
  }, [navigate, queryClient]);

  // 改密成功：服务端已吊销全部会话，清空缓存并回到登录页。
  const handlePasswordChanged = useCallback(() => {
    setPasswordModalOpen(false);
    queryClient.clear();
    message.success('密码已修改，请使用新密码重新登录');
    navigate('/login', { replace: true });
  }, [navigate, queryClient]);

  const menu = (
    <Menu
      // 契约 8.3.8：Menu 的 theme 必须跟随模式，不得写死 "dark"。
      theme={theme}
      mode="inline"
      selectedKeys={[selectedKey(location.pathname)]}
      // 契约 8.3.10：导航项单一来源 NAV_ITEMS（components/navItems.ts）；
      // 这里只做形状映射（antd Menu 的 ItemType 要求）。
      items={visibleNav.map(({ key, icon, label }) => ({ key, icon, label }))}
      onClick={({ key }) => {
        setMobileNavOpen(false);
        navigate(key);
      }}
    />
  );

  const brand = (
    <div className="app-brand">
      {/* 折叠态只留 "OM" 字标，不把 mark 单独留在侧栏——它的首读是
          「轴 + 弧」的抽象符号，单独出现容易和导航图标混淆。 */}
      {collapsed && !isMobile ? null : (
        <BrandMark size={20} decorative className="app-brand-mark" />
      )}
      <Typography.Text strong className="app-brand-text" style={{ fontSize: 16 }}>
        {collapsed && !isMobile ? 'OM' : '云枢 OpsMind'}
      </Typography.Text>
    </div>
  );

  return (
    <ConfigProvider theme={themeConfig(theme)}>
      <Layout style={{ height: '100vh', overflow: 'hidden' }}>
        {!isMobile ? (
          <Layout.Sider
            collapsible
            collapsed={collapsed}
            onCollapse={(value) => setSidebarCollapsed(value)}
            width={220}
            style={{ height: '100vh', overflow: 'auto' }}
          >
            {brand}
            {/*
              六期打磨 sprint 4（走查 medium）：折叠条 `.ant-layout-sider-trigger`
              是 `position: fixed; bottom: 0`（高 triggerHeight = controlHeightLG
              45 + marginXXS×2 = 53px，本主题实测 53），而 sider 自身
              `overflow: auto` 的滚动区不把固定定位的折叠条算进底部留白——
              1366×768 下「设置」项被压住 26px（1280×720 下「批量」「设置」
              两项都被吞），点该项文字中部命中的是折叠条，侧栏被折叠而不是
              跳转。菜单外再包一层底部内边距，末两项可滚到折叠条上方。
            */}
            <div style={{ paddingBottom: SIDER_TRIGGER_HEIGHT }}>{menu}</div>
          </Layout.Sider>
        ) : null}

        <Layout style={{ height: '100vh', overflow: 'hidden' }}>
          <Layout.Header
            className="app-header"
            style={{
              height: 48,
              lineHeight: '48px',
              padding: '0 16px',
              display: 'flex',
              alignItems: 'center',
              gap: 12,
            }}
          >
            <Space size={12} style={{ minWidth: 0 }}>
              {isMobile ? (
                <Button
                  type="text"
                  icon={<MenuOutlined />}
                  aria-label="打开导航"
                  onClick={() => setMobileNavOpen(true)}
                />
              ) : (
                <Typography.Text type="secondary" ellipsis>
                  {NAV_ITEMS.find((item) => item.key === selectedKey(location.pathname))?.label}
                </Typography.Text>
              )}
            </Space>

            <div style={{ flex: 1 }} />

            <ThemeSwitcher compact={isMobile} />

            <Dropdown
              placement="bottomRight"
              menu={{
                items: [
                  // 角色徽标的窄屏兜底：< md 时顶栏不放 Tag（会挤爆单行），
                  // 角色仍在用户菜单首项可见。
                  { key: 'role', disabled: true, label: `角色：${roleLabel(role)}` },
                  // 审批减负批：待审批浏览器通知开关（仅持有审批权限的
                  // 角色可见；开启时请求 Notification 授权，被拒/不支持
                  // 时回到关闭并一次性提示）。L4：label 带
                  // role=menuitemcheckbox + aria-checked（菜单点击即关闭，
                  // 读屏与视觉都要有选中态可依）。
                  ...(canDecide
                    ? [
                        {
                          key: 'approval-notify',
                          icon: <BellOutlined />,
                          label: (
                            <span
                              role="menuitemcheckbox"
                              aria-checked={approvalNotify.notifyEnabled}
                            >
                              待审批提醒：{approvalNotify.notifyEnabled ? '已开启' : '已关闭'}
                            </span>
                          ),
                        },
                        { type: 'divider' as const },
                      ]
                    : []),
                  { key: 'password', icon: <KeyOutlined />, label: '修改密码' },
                  { type: 'divider' },
                  { key: 'logout', icon: <LogoutOutlined />, label: '退出登录' },
                ],
                onClick: ({ key }) => {
                  if (key === 'logout') {
                    void handleLogout();
                  }
                  if (key === 'password') {
                    setPasswordModalOpen(true);
                  }
                  if (key === 'approval-notify') {
                    approvalNotify.toggleNotify();
                  }
                },
              }}
            >
              <Button type="text" loading={loggingOut}>
                <Space size={8}>
                  <Avatar size="small" icon={<UserOutlined />} />
                  <span>{meQuery.data?.user.username ?? ''}</span>
                  {!isMobile ? (
                    <Tag color={roleTagColor(role)} style={{ marginInlineEnd: 0 }} title="当前角色">
                      {roleLabel(role)}
                    </Tag>
                  ) : null}
                </Space>
              </Button>
            </Dropdown>

            <ChangePasswordModal
              open={passwordModalOpen || mustChangePassword}
              onClose={() => {
                // must_change 未完成时不允许关闭（服务端其余端点均 403）。
                if (!mustChangePassword) {
                  setPasswordModalOpen(false);
                }
              }}
              onSuccess={handlePasswordChanged}
            />
          </Layout.Header>

          <Layout.Content
            className={
              isChatPath(location.pathname)
                ? 'app-content app-content--chat'
                : isReplayPath(location.pathname)
                  ? 'app-content app-content--replay'
                  : 'app-content'
            }
          >
            {mustChangePassword ? (
              // must_change_password 会话在服务端只放行 me/logout/change-password，
              // 页面组件继续挂载只会对每个查询返回 403 并渲染「加载失败」横幅
              //（评审 low：改密弹窗背后是多条英文 PASSWORD_CHANGE_REQUIRED 与
              //「模型供应商加载失败」，看起来像系统故障）。这里直接不挂载页面。
              <Result
                status="warning"
                title="请先修改密码"
                subTitle="首次登录或管理员重置密码后，必须先设置新密码才能使用其他功能。"
                extra={
                  <Button type="primary" onClick={() => setPasswordModalOpen(true)}>
                    修改密码
                  </Button>
                }
              />
            ) : (
              <Outlet />
            )}
          </Layout.Content>
        </Layout>

        <Drawer
          open={isMobile && mobileNavOpen}
          placement="left"
          size={240}
          onClose={() => setMobileNavOpen(false)}
          styles={{ body: { padding: 0, background: 'var(--color-bg-shell)' } }}
        >
          {brand}
          {menu}
        </Drawer>
      </Layout>
    </ConfigProvider>
  );
}
