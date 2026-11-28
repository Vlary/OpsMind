import { describe, expect, it } from 'vitest';

import { describeFailure } from '../components/admin/apiError';
import { FORBIDDEN_MESSAGE, toContractErrorResponse, toForbiddenResponse } from './client';

// 00012：已登录但缺少权限（403）。api 层统一归一化为
// { code: 'FORBIDDEN', message: '无权访问' }，页面不再展示后端原始
// 错误码/英文 message；专用 403（来源校验、职责分离等）保持原样。

async function bodyOf(response: Response): Promise<{
  error: { code: string; message: string; request_id: string; details: unknown };
}> {
  return (await response.json()) as {
    error: { code: string; message: string; request_id: string; details: unknown };
  };
}

describe('toForbiddenResponse：403 归一化', () => {
  it('通用 FORBIDDEN 改写为「无权访问」并保留 request_id', async () => {
    const original = new Response(
      JSON.stringify({
        error: {
          code: 'FORBIDDEN',
          message: 'missing permission users:read',
          request_id: 'req-403',
          details: { permission: 'users:read' },
        },
      }),
      { status: 403 },
    );
    const next = await toForbiddenResponse(original);
    expect(next).not.toBe(original);
    expect(next.status).toBe(403);
    expect(next.headers.get('Content-Type')).toContain('application/json');
    const body = await bodyOf(next);
    expect(body.error.code).toBe('FORBIDDEN');
    expect(body.error.message).toBe(FORBIDDEN_MESSAGE);
    expect(body.error.message).toBe('无权访问');
    expect(body.error.request_id).toBe('req-403');
    expect(body.error.details).toBeNull();
  });

  it('代理规范化后的 403（NETWORK_ERROR 体）也归一化为「无权访问」', async () => {
    const proxy = new Response('forbidden', { status: 403 });
    const contract = await toContractErrorResponse(proxy);
    const next = await toForbiddenResponse(contract);
    const body = await bodyOf(next);
    expect(body.error.code).toBe('FORBIDDEN');
    expect(body.error.message).toBe('无权访问');
  });

  it('空 body 403 用 X-Request-ID 头兜底', async () => {
    const original = new Response('', {
      status: 403,
      headers: { 'X-Request-ID': 'req-header' },
    });
    const body = await bodyOf(await toForbiddenResponse(original));
    expect(body.error.code).toBe('FORBIDDEN');
    expect(body.error.request_id).toBe('req-header');
  });

  it('专用 403 错误码原样透传（同对象）', async () => {
    for (const code of [
      'ORIGIN_FORBIDDEN',
      'APPROVAL_SELF_DECISION',
      'COMMAND_FORBIDDEN',
      'PASSWORD_CHANGE_REQUIRED',
      'SELF_REDEEM_FORBIDDEN',
      'TERMINAL_APPROVAL_REQUIRED',
    ]) {
      const original = new Response(
        JSON.stringify({ error: { code, message: 'specific', request_id: 'r' } }),
        { status: 403 },
      );
      expect(await toForbiddenResponse(original), code).toBe(original);
    }
  });

  // 00017 防回归：终端/RDP 授权模型改造时，TERMINAL_APPROVAL_REQUIRED（没有
  // 有效授权时开会话的 403）曾被归一化成通用 FORBIDDEN「无权访问」，导致
  // 终端/桌面页的「申请授权」按钮（以该码为渲染条件）永远不出现。这里把
  // 后端实际以 403 状态写出的专用错误码整理成手写清单，逐个断言原样透传
  // ——后端再新增专用 403 码时必须同步补进本清单与 client.ts 的
  // SPECIFIC_FORBIDDEN_CODES，缺一个本用例即失败。
  //
  // 清单来源（后端守卫/处理器中显式写 403 的位置，2026-11 核对）：
  // - internal/authz/middleware.go / guards.go：ORIGIN_FORBIDDEN（Origin 守卫）、
  //   FORBIDDEN（通用权限拒绝，应归一化，不在本清单）；
  // - internal/apierr/error.go Status()：COMMAND_FORBIDDEN、APPROVAL_DENIED
  //   （APPROVAL_DENIED 仅为 store 状态/agent 工具错误码，全仓无 HTTP 写出点，
  //   不列入）；
  // - internal/httpapi/approvals.go：APPROVAL_SELF_DECISION；
  // - internal/httpapi/conversation_handlers.go：APPROVAL_MODE_WIDENING_FORBIDDEN；
  // - internal/httpapi/middleware.go、term_handlers.go、rdp_handlers.go：
  //   PASSWORD_CHANGE_REQUIRED；
  // - internal/httpapi/auth_handlers.go：SELF_REDEEM_FORBIDDEN；
  // - internal/httpapi/grant_handlers.go：TERMINAL_APPROVAL_REQUIRED、
  //   TERMINAL_GRANT_KIND_MISMATCH；
  // - internal/httpapi/users_handlers.go：EMAIL_IMMUTABLE（管理员/审批者邮箱
  //   冻结；不在 openapi.yaml ErrorCode 枚举内，但后端实际以 403 返回）；
  // - TOOL_FORBIDDEN：仅 agent 工具错误码（agent/runner.go），无 HTTP 写出点，
  //   前端名单既有条目防御性保留，列入清单以保证白名单不被误删。
  const BACKEND_SPECIFIC_FORBIDDEN_CODES = [
    'ORIGIN_FORBIDDEN',
    'APPROVAL_SELF_DECISION',
    'APPROVAL_MODE_WIDENING_FORBIDDEN',
    'COMMAND_FORBIDDEN',
    'PASSWORD_CHANGE_REQUIRED',
    'SELF_REDEEM_FORBIDDEN',
    'TERMINAL_APPROVAL_REQUIRED',
    'TERMINAL_GRANT_KIND_MISMATCH',
    'EMAIL_IMMUTABLE',
    'TOOL_FORBIDDEN',
  ];

  it('后端实际使用的专用 403 码全部原样透传（缺一个即失败）', async () => {
    for (const code of BACKEND_SPECIFIC_FORBIDDEN_CODES) {
      const original = new Response(
        JSON.stringify({ error: { code, message: 'specific', request_id: 'r' } }),
        { status: 403 },
      );
      expect(await toForbiddenResponse(original), code).toBe(original);
    }
  });

  it('非 403 响应不做处理（401/200 原样返回）', async () => {
    const unauthorized = new Response(
      JSON.stringify({ error: { code: 'FORBIDDEN', message: 'x', request_id: '' } }),
      { status: 401 },
    );
    expect(await toForbiddenResponse(unauthorized)).toBe(unauthorized);

    const ok = new Response('{"items":[]}', { status: 200 });
    expect(await toForbiddenResponse(ok)).toBe(ok);
  });

  it('归一化后的失败经 describeFailure 得到中文文案，不是原始错误码', async () => {
    const original = new Response(
      JSON.stringify({
        error: { code: 'FORBIDDEN', message: 'permission denied', request_id: '' },
      }),
      { status: 403 },
    );
    const body = await bodyOf(await toForbiddenResponse(original));
    const text = describeFailure({
      code: body.error.code,
      message: body.error.message,
      requestId: body.error.request_id,
      details: null,
      status: 403,
    });
    expect(text).toBe('无权访问');
    expect(text).not.toContain('FORBIDDEN');
    expect(text).not.toContain('permission denied');
  });
});
