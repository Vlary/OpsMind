import { AUTH_STATE_FILE } from './helpers';
import { expect, test } from './fixtures';

// 密码策略批（契约 12.8）：管理员换绑 operator/auditor 的邮箱必须成功且
// 把「会话吊销 / 审批作废 / 旧邮箱收通知」的后果讲清；admin/approver 的
// 登记邮箱是密码重置通道，服务端冻结（403 EMAIL_IMMUTABLE）——入口在
// 界面上禁用并说明原因与出路。
//
// 列表与 PATCH 全部走路由替身：用例只锁界面行为，不依赖 e2e 后端的
// 用户数据与 SMTP 投递状态。

test.use({ storageState: AUTH_STATE_FILE });

function makeUser(overrides: {
  id: string;
  username: string;
  role: string;
  email?: string;
  enabled?: boolean;
}) {
  return {
    enabled: true,
    display_name: '',
    email: '',
    invite_pending: false,
    must_change_password: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  };
}

const ADMIN = makeUser({ id: 'u-admin', username: 'admin', role: 'admin', email: 'admin@example.com' });
const OPERATOR = makeUser({
  id: 'u-op',
  username: 'op-e2e',
  role: 'operator',
  email: 'op-e2e@example.com',
});
const APPROVER = makeUser({
  id: 'u-appr',
  username: 'appr-e2e',
  role: 'approver',
  email: 'appr-e2e@example.com',
});

test.describe('用户邮箱换绑（契约 12.8）', () => {
  test('operator 可换绑且成功提示说明后果', async ({ page }) => {
    // glob 的 ? 是通配符，列表请求（/api/users?limit=200）用正则匹配。
    await page.route(/\/api\/users\?/, async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ items: [ADMIN, OPERATOR, APPROVER] }),
      });
    });
    await page.route(/\/api\/users\/u-op$/, async (route) => {
      if (route.request().method() !== 'PATCH') {
        await route.continue();
        return;
      }
      const body = route.request().postDataJSON() as { email?: string };
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ ...OPERATOR, email: body.email ?? OPERATOR.email }),
      });
    });

    await page.goto('/users');
    const row = page.getByRole('row', { name: /op-e2e/ });
    await expect(row).toBeVisible({ timeout: 20_000 });

    await row.getByRole('button', { name: /修改\s*邮箱/ }).click();
    const dialog = page.getByRole('dialog', { name: /修改邮箱/ });
    await expect(dialog).toBeVisible();

    await dialog.getByLabel('新邮箱').fill('op-new@example.com');
    // 后果警示常驻弹窗（保存成功后弹窗关闭，先断言再保存）。
    await expect(dialog.getByText(/旧邮箱会收到一封变更通知/)).toBeVisible();
    await dialog.getByRole('button', { name: /保\s*存/ }).click();

    // 成功提示必须写明换绑后果（会话吊销、审批作废、旧邮箱收通知）；
    // 同一后果文案也在弹窗警示里——限定到消息容器，避免同文案双命中
    // 触发 strict mode violation。
    await expect(page.getByText(/已更新 op-e2e 的邮箱/)).toBeVisible();
    await expect(
      page.locator('.ant-message').getByText(/旧邮箱会收到一封变更通知/),
    ).toBeVisible();
  });

  test('approver 的修改邮箱入口禁用，悬浮说明原因', async ({ page }) => {
    await page.route(/\/api\/users\?/, async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ items: [ADMIN, OPERATOR, APPROVER] }),
      });
    });

    await page.goto('/users');
    const row = page.getByRole('row', { name: /appr-e2e/ });
    await expect(row).toBeVisible({ timeout: 20_000 });

    const button = row.getByRole('button', { name: /修改\s*邮箱/ });
    await expect(button).toBeDisabled();
    // disabled 按钮本身不派发 mouseenter；ActionButton 的 Tooltip 挂在
    // 外层 span 上，hover 该行内按钮位置即可触发。
    await button.hover();
    await expect(
      page.getByText('管理员与审批者账号的邮箱不可修改，如需更换请停用后重新创建'),
    ).toBeVisible();
  });
});
