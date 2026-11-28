import createClient from 'openapi-fetch';
import { describe, expect, it, vi } from 'vitest';

// S1（审查发现）回归锁定：撤销授权的 DELETE 必须打到带 {id} 的路径模板。
//
// openapi-fetch 只替换模板里真实存在的占位符——旧写法把 delete 挂在
// /api/term/grants（模板无 {id}）上并传 params.path.id 时，id 会被静默
// 丢弃，实际请求是 DELETE /api/term/grants（后端无此路由，返回非 JSON
// 404），「撤销」整体失效。
//
// 这里用独立 client（注入 revokeGrant 的 client 参数）+ middleware 截获
// openapi-fetch 真实构造出的请求 URL 断言。该用例在旧写法上失败的原因：
// 旧调用生成的 URL 是 "…/api/term/grants"（无 id 段），下面的 toBe 断言
// 直接不相等——即撤销请求从未携带授权 id，后端无从知道要撤销哪条。

import { revokeGrant } from '../grantFlow';

/** middleware 直接回 204，不真发网络请求；request.url 即最终请求地址。 */
function captureClient(urls: string[]) {
  const client = createClient<import('../../../api/schema').paths>({
    baseUrl: 'http://revoke.test',
  });
  client.use({
    onRequest: ({ request }) => {
      urls.push(request.url);
      return new Response(null, { status: 204 });
    },
  });
  return client;
}

describe('revokeGrant（撤销授权的请求地址，S1 回归）', () => {
  it('终端授权撤销：DELETE /api/term/grants/{id}，id 在 URL 路径里', async () => {
    const urls: string[] = [];
    const approvalId = '0b8f6c1e-8f2e-4c3a-9d1b-2e3f4a5b6c7d';
    // writeHeaders() 读 window.location.origin（生产 client 注入 Origin 用）；
    // node 测试环境注入最小 window（参考 apiErrorMatrix.test.ts）。
    vi.stubGlobal('window', { location: { origin: 'http://localhost:4173' } });
    try {
      await revokeGrant('term', approvalId, captureClient(urls));
    } finally {
      vi.unstubAllGlobals();
    }
    expect(urls).toHaveLength(1);
    // 精确断言完整 URL：旧写法（/api/term/grants 无 {id} 模板）生成的 URL
    // 没有 id 段，本断言失败。
    expect(urls[0]).toBe(`http://revoke.test/api/term/grants/${approvalId}`);
  });

  it('RDP 授权撤销：DELETE /api/rdp/grants/{id}，id 在 URL 路径里', async () => {
    const urls: string[] = [];
    const approvalId = '0b8f6c1e-8f2e-4c3a-9d1b-2e3f4a5b6c7d';
    vi.stubGlobal('window', { location: { origin: 'http://localhost:4173' } });
    try {
      await revokeGrant('rdp', approvalId, captureClient(urls));
    } finally {
      vi.unstubAllGlobals();
    }
    expect(urls).toHaveLength(1);
    expect(urls[0]).toBe(`http://revoke.test/api/rdp/grants/${approvalId}`);
  });
});
