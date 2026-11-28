import type { BrowserContext } from '@playwright/test';

import { createApprovedGrant, expect, test, type Page } from './fixtures';
import { AUTH_STATE_FILE, OPERATOR_STATE_FILE, REVIEWER_STATE_FILE } from './helpers';

// 00017 终端/RDP 授权的走界面端到端。此前没有任何用例点击过「申请授权」
// 按钮——client.ts 的 403 归一化把 TERMINAL_APPROVAL_REQUIRED 改写成通用
// FORBIDDEN 时，终端/桌面页的申请入口静默失效（按钮永不出现），e2e 全绿。
// 本文件补上三条真链路：
//  ① 运维工程师在终端页点「打开终端」→ 看到「申请授权」入口 → 填理由提交
//     → 审批者在 /approvals 界面批准 → 运维工程师成功打开会话（假 sshd）；
//  ② 管理员在终端页「授权管理」撤销授权 → 该用户再开会话被拒（403 文案）；
//  ③ RDP 同构一条：申请 → 批准 → 建立会话 → 管理员撤销 → 活动会话被断开、
//     再开会话被拒。
//
// 账号与探针同 polish-rbac-round2：服务器由 admin 会话创建（operator 无
// asset:write）；授权申请用 operator 页面会话（走界面），批准用 reviewer
// 自己的会话在审批页点「批准」（approver 有 approval:decide、非发起人，
// 服务端职责分离天然满足）。

const ORIGIN = 'http://localhost:4173';

async function createServer(page: Page, body: Record<string, unknown>) {
  const created = await page.request.post('/api/servers', {
    headers: { Origin: ORIGIN },
    data: body,
  });
  expect(created.status(), await created.text()).toBe(201);
  return (await created.json()) as { id: string; name: string };
}

/**
 * 在 TermPage/RdpPage 的服务器下拉里选中指定服务器。下拉关闭了虚拟滚动
 *（virtual={false}，见 TermPage），但全量并行时其它 spec 累积的服务器会把
 * 目标项（created_at 升序）排到视口外，仍需方向键驱动滚动（同
 * term-recordings.spec.ts 的做法）。
 */
async function selectServer(page: Page, ariaLabel: string, name: string) {
  await page.getByRole('combobox', { name: ariaLabel }).click();
  const option = page.locator('.ant-select-item-option', { hasText: name }).first();
  for (let i = 0; i < 60 && !(await option.isVisible()); i++) {
    await page.keyboard.press('ArrowDown');
  }
  await option.click();
}

test.describe('00017 终端授权走界面（申请 → 批准 → 开会话）', () => {
  test('运维工程师申请（填理由）→ 审批者界面批准 → 成功打开终端会话', async ({ browser }) => {
    // 1) admin 建一台指向假 sshd 的服务器（operator 无 asset:write）。
    const adminContext = await browser.newContext({ storageState: AUTH_STATE_FILE });
    const adminPage = await adminContext.newPage();
    const server = await createServer(adminPage, {
      name: `grant-flow-term-${Date.now()}`,
      host: '127.0.0.1',
      port: 18083,
      os: 'linux',
      auth_method: 'password',
      username: 'e2e',
      password: 'e2e-ssh-pass',
      auto_exec_enabled: false,
    });

    const operatorContext = await browser.newContext({ storageState: OPERATOR_STATE_FILE });
    const operatorPage = await operatorContext.newPage();
    // reviewer 上下文在正文内创建，finally 按可空处理。
    let reviewerContext: BrowserContext | null = null;
    try {
      await operatorPage.goto('/term');
      await selectServer(operatorPage, '选择服务器', server.name);

      // 2) 没有授权时点「打开终端」：403 TERMINAL_APPROVAL_REQUIRED 透传
      //    （client.ts 白名单），错误横幅带「申请授权」入口——归一化吞掉该
      //    码时按钮永不出现，这是本文件要锁住的核心回归。
      await operatorPage.getByRole('button', { name: /打开终端/ }).click();
      const errorAlert = operatorPage.locator('.ant-alert-error');
      await expect(errorAlert).toContainText('需要先获得他人批准的授权', { timeout: 20_000 });
      const applyButton = operatorPage.getByRole('button', { name: /申\s*请终端授权/ });
      await expect(applyButton).toBeVisible();

      // 3) 申请表单：理由必填（1–500 字，AntD showCount）。空理由被表单拦下。
      await applyButton.click();
      const dialog = operatorPage.getByRole('dialog');
      await expect(dialog).toBeVisible();
      await expect(dialog).toContainText(server.name);
      const reasonBox = dialog.getByRole('textbox', { name: '申请理由' });
      await dialog.getByRole('button', { name: /提\s*交\s*申\s*请/ }).click();
      await expect(dialog.getByText('请填写申请理由')).toBeVisible();
      await reasonBox.fill('e2e: 排查该服务器 sshd 异常，需要查看进程与日志');
      await dialog.getByRole('button', { name: /提\s*交\s*申\s*请/ }).click();

      // 4) 提交成功 → 等待审批提示（轮询 5s 一次，有界）。
      const pending = operatorPage.getByTestId('term-grant-pending');
      await expect(pending).toBeVisible({ timeout: 20_000 });
      await expect(pending).toContainText('终端授权申请审批中');

      // 5) 审批者（approver 角色，非发起人）在审批页界面批准。
      reviewerContext = await browser.newContext({ storageState: REVIEWER_STATE_FILE });
      const reviewerPage = await reviewerContext.newPage();
      await reviewerPage.goto('/approvals');
      const card = reviewerPage.locator('.chat-approval', { hasText: server.name }).first();
      await expect(card).toBeVisible({ timeout: 20_000 });
      // 授权申请卡：不显示风险徽章（绿色「安全」）与门限行，显示申请理由与
      // 长期有效说明。
      await expect(card).toContainText('申请终端授权');
      await expect(card).toContainText('e2e: 排查该服务器 sshd 异常');
      await expect(card).toContainText('批准后长期有效，管理员可随时撤销');
      await expect(card).not.toContainText('安全');
      await expect(card).not.toContainText('门限下请求审批');
      await card.getByRole('button', { name: /批\s*准/ }).click();

      // 6) 发起人侧轮询到批准（5s 间隔）→ 已批准提示 → 打开会话（真链路）。
      await expect(operatorPage.getByTestId('term-grant-approved')).toBeVisible({
        timeout: 30_000,
      });
      await operatorPage.getByRole('button', { name: /打开终端/ }).click();
      const terminal = operatorPage.locator('[data-testid="term-viewport"] .xterm');
      await expect(terminal).toBeVisible({ timeout: 20_000 });
      await expect(
        operatorPage.locator('[data-testid="term-viewport"]').getByText(/fake-sshd ready/),
      ).toBeVisible({ timeout: 20_000 });

    } finally {
      // H3: cleanup must run even when assertions fail. Delete the server
      // BEFORE closing contexts: after close() the request context is gone
      // and delete() would throw TargetClosedError (order aligned with
      // polish-rbac-round2). Session/approval rows stay as audit facts.
      await adminPage.request.delete(`/api/servers/${server.id}`, { headers: { Origin: ORIGIN } });
      await adminContext.close();
      await operatorContext.close();
      if (reviewerContext) {
        await reviewerContext.close();
      }
    }
  });
});

test.describe('00017 管理员撤销授权（终端）', () => {
  test('撤销后授权管理行消失，运维工程师再开会话被拒', async ({ browser }) => {
    const adminContext = await browser.newContext({ storageState: AUTH_STATE_FILE });
    const adminPage = await adminContext.newPage();
    const server = await createServer(adminPage, {
      name: `grant-revoke-term-${Date.now()}`,
      host: '127.0.0.1',
      port: 18083,
      os: 'linux',
      auth_method: 'password',
      username: 'e2e',
      password: 'e2e-ssh-pass',
      auto_exec_enabled: false,
    });

    // operator 经夹具申请并由 reviewer 批准（API 造数），界面只做验证。
    const operatorContext = await browser.newContext({ storageState: OPERATOR_STATE_FILE });
    const operatorPage = await operatorContext.newPage();
    await createApprovedGrant(operatorPage, server.id, 'term');

    // operator 侧看到已批准授权提示。
    try {
      await operatorPage.goto('/term');
      await expect(operatorPage.getByTestId('term-available-grants')).toBeVisible({
        timeout: 20_000,
      });

      // admin 在终端页「授权管理」撤销：确认框明确说明会立即断开活动会话。
      await adminPage.goto('/term');
      const adminPanel = adminPage.getByTestId('term-grant-admin');
      await expect(adminPanel).toBeVisible({ timeout: 20_000 });
      const row = adminPanel.locator('.ant-table-row', { hasText: server.name }).first();
      await expect(row).toBeVisible({ timeout: 20_000 });
      await row.getByRole('button', { name: /撤\s*销/ }).click();
      const confirm = adminPage.locator('.ant-popover');
      await expect(confirm).toContainText('活动会话会被立即断开');
      await confirm.getByRole('button', { name: /撤\s*销/ }).click();
      // 撤销成功后列表刷新，该授权（已撤销）从「有效授权」里消失。
      await expect(row).not.toBeVisible({ timeout: 20_000 });

      // operator 再开会话：403 TERMINAL_APPROVAL_REQUIRED（错误横幅新文案）。
      await operatorPage.getByRole('button', { name: /打开终端/ }).click();
      await expect(operatorPage.locator('.ant-alert-error')).toContainText(
        '需要先获得他人批准的授权',
        { timeout: 20_000 },
      );

    } finally {
      // H3: cleanup must run even when assertions fail. Delete the server
      // BEFORE closing contexts: after close() the request context is gone
      // and delete() would throw TargetClosedError (order aligned with
      // polish-rbac-round2). Session/approval rows stay as audit facts.
      await adminPage.request.delete(`/api/servers/${server.id}`, { headers: { Origin: ORIGIN } });
      await adminContext.close();
      await operatorContext.close();
    }
  });
});

test.describe('00017 RDP 同构（申请 → 批准 → 会话 → 撤销断开）', () => {
  test('管理员撤销后活动 RDP 会话被断开，再开会话被拒', async ({ browser }) => {
    const adminContext = await browser.newContext({ storageState: AUTH_STATE_FILE });
    const adminPage = await adminContext.newPage();
    const server = await createServer(adminPage, {
      name: `grant-flow-rdp-${Date.now()}`,
      host: '127.0.0.1',
      port: 3389,
      os: 'windows',
      auth_method: 'password_ntlm',
      username: 'Administrator',
      password: 'not-a-real-password',
      auto_exec_enabled: false,
    });

    const operatorContext = await browser.newContext({ storageState: OPERATOR_STATE_FILE });
    const operatorPage = await operatorContext.newPage();
    await createApprovedGrant(operatorPage, server.id, 'rdp');

    try {
      await operatorPage.goto('/rdp');
      await selectServer(operatorPage, '选择 Windows 服务器', server.name);
      // 有有效授权：直接连接（假 guacd 握手进入「已连接」，同 p2 sprint 3）。
      await operatorPage.getByRole('button', { name: /连\s*接/ }).click();
      await expect(operatorPage.locator('.ant-tag', { hasText: '已连接' }).first()).toBeVisible({
        timeout: 20_000,
      });

      // admin 撤销：立即断开该授权建立的活动会话（ended_reason=grant_revoked）。
      await adminPage.goto('/rdp');
      const adminPanel = adminPage.getByTestId('rdp-grant-admin');
      await expect(adminPanel).toBeVisible({ timeout: 20_000 });
      const row = adminPanel.locator('.ant-table-row', { hasText: server.name }).first();
      await expect(row).toBeVisible({ timeout: 20_000 });
      await row.getByRole('button', { name: /撤\s*销/ }).click();
      const confirm = adminPage.locator('.ant-popover');
      await expect(confirm).toContainText('活动会话会被立即断开');
      await confirm.getByRole('button', { name: /撤\s*销/ }).click();

      // operator 侧：会话被服务端断开（「连接已断开」），再开会话被拒。
      await expect(operatorPage.getByText(/连接已断开/).first()).toBeVisible({ timeout: 30_000 });
      await operatorPage.getByRole('button', { name: /新建会话/ }).click();
      await expect(operatorPage.locator('.ant-alert-error')).toContainText(
        '需要先获得他人批准的授权',
        { timeout: 20_000 },
      );

    } finally {
      // H3: cleanup must run even when assertions fail. Delete the server
      // BEFORE closing contexts: after close() the request context is gone
      // and delete() would throw TargetClosedError (order aligned with
      // polish-rbac-round2). Session/approval rows stay as audit facts.
      await adminPage.request.delete(`/api/servers/${server.id}`, { headers: { Origin: ORIGIN } });
      await adminContext.close();
      await operatorContext.close();
    }
  });
});
