import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// 00017 授权模型改造的纯函数锁定（grantFlow.ts，TermPage/RdpPage 共用）：
// 申请理由上限、有界轮询（M3：5 分钟快轮询 → 20s 降频 → 审批窗口到点停止）、
// 409 占用者文案、本人授权判定（H1）与撤销视图标签、申请锚点按用户隔离（M4）、
// 码点计数（建议）。

import { makeFailure } from '../../../components/admin/apiError';
import {
  countReasonChars,
  describeGrantAlreadyHeld,
  describeSessionConflict,
  clearStoredGrantApprovalId,
  clearStoredGrantAnchors,
  grantKindLabel,
  grantRefetchIntervalMs,
  GRANT_POLL_INTERVAL_MS,
  GRANT_POLL_SLOW_INTERVAL_MS,
  GRANT_POLL_WINDOW_MS,
  hasGrantForServer,
  isGrantAnchorOwner,
  readStoredGrantApprovalId,
  sessionHolderDisplayName,
  storeGrantApprovalId,
} from '../grantFlow';

describe('grantRefetchIntervalMs（申请状态有界轮询）', () => {
  it('pending 按 5s 间隔继续轮询', () => {
    expect(grantRefetchIntervalMs('pending', 0, null)).toBe(GRANT_POLL_INTERVAL_MS);
    expect(grantRefetchIntervalMs(undefined, 1, null)).toBe(GRANT_POLL_INTERVAL_MS);
  });

  it('终态（approved/denied/expired）停止轮询', () => {
    expect(grantRefetchIntervalMs('approved', 0, null)).toBe(false);
    expect(grantRefetchIntervalMs('denied', 0, null)).toBe(false);
    expect(grantRefetchIntervalMs('expired', 0, null)).toBe(false);
  });

  it('前 5 分钟窗口内按 5s；窗口耗尽后降为 20s（M3：与 30 分钟审批窗口匹配）', () => {
    expect(grantRefetchIntervalMs('pending', GRANT_POLL_WINDOW_MS - 1, null)).toBe(
      GRANT_POLL_INTERVAL_MS,
    );
    expect(grantRefetchIntervalMs('pending', GRANT_POLL_WINDOW_MS, null)).toBe(
      GRANT_POLL_SLOW_INTERVAL_MS,
    );
    // expires_at 未到（窗口还有 10 分钟）时降频继续，不停止。
    expect(grantRefetchIntervalMs('pending', GRANT_POLL_WINDOW_MS + 60_000, 10 * 60_000)).toBe(
      GRANT_POLL_SLOW_INTERVAL_MS,
    );
  });

  it('审批窗口（expires_at+宽限）到点后停止（数据未到时按降频继续）', () => {
    // deadlineFromStartMs=0 表示 expires_at 即轮询开始时刻：窗口早已结束。
    expect(grantRefetchIntervalMs('pending', GRANT_POLL_WINDOW_MS, 0)).toBe(false);
    expect(grantRefetchIntervalMs('pending', GRANT_POLL_WINDOW_MS + 120_000, null)).toBe(
      GRANT_POLL_SLOW_INTERVAL_MS,
    );
  });
});

describe('sessionHolderDisplayName / describeSessionConflict（409 占用者点名）', () => {
  it('错误体带 holder_display_name 时点名占用者', () => {
    const failure = makeFailure('TERM_SESSION_EXISTS', 'server already has an active session');
    failure.details = { holder_display_name: '张三' };
    expect(sessionHolderDisplayName(failure)).toBe('张三');
    expect(describeSessionConflict('term', failure)).toContain('该服务器上的会话正由 张三 使用');
  });

  it('RDP 同构文案', () => {
    const failure = makeFailure('RDP_SESSION_EXISTS', 'server already has an active rdp session');
    failure.details = { holder_display_name: 'operator' };
    expect(describeSessionConflict('rdp', failure)).toContain('正由 operator 使用');
  });

  it('字段缺省或空白时返回 null，由调用方沿用原场景文案', () => {
    expect(sessionHolderDisplayName(makeFailure('TERM_SESSION_EXISTS', 'x'))).toBeNull();
    const blank = makeFailure('TERM_SESSION_EXISTS', 'x');
    blank.details = { holder_display_name: '   ' };
    expect(sessionHolderDisplayName(blank)).toBeNull();
    expect(describeSessionConflict('term', blank)).toBeNull();
  });

  it('非 409 占用错误码返回 null', () => {
    expect(describeSessionConflict('term', makeFailure('TERM_SESSION_LIMIT', 'x'))).toBeNull();
    // 错误码与 kind 不匹配（跨类型）同样不接管。
    expect(describeSessionConflict('rdp', makeFailure('TERM_SESSION_EXISTS', 'x'))).toBeNull();
  });
});

describe('describeGrantAlreadyHeld（重复申请 409 兜底文案）', () => {
  it('按类型给出「已有授权、直接开会话」的可操作提示', () => {
    expect(describeGrantAlreadyHeld('term')).toBe('你已有该服务器的终端授权，可直接打开会话');
    expect(describeGrantAlreadyHeld('rdp')).toBe('你已有该服务器的远程桌面授权，可直接打开会话');
  });
});

describe('hasGrantForServer（申请前的本人有效授权预检，H1）', () => {
  const grants = [
    { requested_by: 'u-1', server_id: 'srv-1', revoked_at: null },
    { requested_by: 'u-1', server_id: 'srv-2', revoked_at: '2026-01-02T00:00:00Z' },
    { requested_by: 'u-2', server_id: 'srv-3', revoked_at: null },
  ];

  it('命中本人未撤销的授权', () => {
    expect(hasGrantForServer(grants, 'srv-1', 'u-1')).toBe(true);
  });

  it('已撤销（revoked_at 非空）不算有效授权', () => {
    expect(hasGrantForServer(grants, 'srv-2', 'u-1')).toBe(false);
  });

  it('他人的授权不算（管理员视图返回全部用户授权，必须按 requested_by 过滤）', () => {
    // srv-3 只有 u-2 的授权：对 u-1 必须不算（管理员视图返回全部用户授权，
    // 若不按 requested_by 过滤，管理员会被误判「已有授权」而无法申请）。
    expect(hasGrantForServer(grants, 'srv-3', 'u-1')).toBe(false);
    // 对照：u-2 对 srv-3 命中本人的授权。
    expect(hasGrantForServer(grants, 'srv-3', 'u-2')).toBe(true);
  });

  it('未选中服务器或用户 id 未加载时为 false', () => {
    expect(hasGrantForServer(grants, null, 'u-1')).toBe(false);
    expect(hasGrantForServer(grants, 'srv-1', '')).toBe(false);
    expect(hasGrantForServer([], 'srv-1', 'u-1')).toBe(false);
  });
});

describe('isGrantAnchorOwner（锚点审批归属校验，M4）', () => {
  it('requested_by 等于当前用户才算本人', () => {
    expect(isGrantAnchorOwner({ requested_by: 'u-1' }, 'u-1')).toBe(true);
    expect(isGrantAnchorOwner({ requested_by: 'u-2' }, 'u-1')).toBe(false);
  });

  it('当前用户 id 未加载（空串）时不判归属', () => {
    expect(isGrantAnchorOwner({ requested_by: 'u-1' }, '')).toBe(false);
  });
});

describe('申请锚点按用户隔离（M4）', () => {
  const storage = new Map<string, string>();

  beforeEach(() => {
    storage.clear();
    vi.stubGlobal('window', {
      sessionStorage: {
        getItem: (key: string) => storage.get(key) ?? null,
        setItem: (key: string, value: string) => void storage.set(key, value),
        removeItem: (key: string) => void storage.delete(key),
      },
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('存取同一用户的审批 id', () => {
    storeGrantApprovalId('term', 'ap-1', 'u-1');
    expect(readStoredGrantApprovalId('term', 'u-1')).toBe('ap-1');
  });

  it('换人登录后读不到且清除上一人的锚点', () => {
    storeGrantApprovalId('term', 'ap-1', 'u-1');
    expect(readStoredGrantApprovalId('term', 'u-2')).toBeNull();
    expect(readStoredGrantApprovalId('term', 'u-1')).toBeNull();
    expect(storage.has('opsmind.term.grant.approval_id')).toBe(false);
  });

  it('用户 id 未加载（空串）时先不判定也不清除', () => {
    storeGrantApprovalId('rdp', 'ap-2', 'u-1');
    expect(readStoredGrantApprovalId('rdp', '')).toBeNull();
    expect(storage.has('opsmind.rdp.grant.approval_id')).toBe(true);
  });

  it('登出清除全部类型的锚点', () => {
    storeGrantApprovalId('term', 'ap-1', 'u-1');
    storeGrantApprovalId('rdp', 'ap-2', 'u-1');
    clearStoredGrantAnchors();
    expect(readStoredGrantApprovalId('term', 'u-1')).toBeNull();
    expect(readStoredGrantApprovalId('rdp', 'u-1')).toBeNull();
  });

  it('单条清除只影响对应类型', () => {
    storeGrantApprovalId('term', 'ap-1', 'u-1');
    storeGrantApprovalId('rdp', 'ap-2', 'u-1');
    clearStoredGrantApprovalId('term');
    expect(readStoredGrantApprovalId('term', 'u-1')).toBeNull();
    expect(readStoredGrantApprovalId('rdp', 'u-1')).toBe('ap-2');
  });
});

describe('countReasonChars（按码点计数）', () => {
  it('Emoji 代理对计为 1 个字符，与后端 rune 计数一致', () => {
    expect(countReasonChars('👍')).toBe(1);
    expect(countReasonChars('👍👍')).toBe(2);
    expect(countReasonChars('排查 nginx 502')).toBe(12); // 2 汉字+2 空格+5 字母+3 数字。
    expect('👍'.length).toBe(2); // UTF-16 码元计数（旧行为）对照。
  });
});

describe('grantKindLabel（管理员授权视图类型标签）', () => {
  it('term → 终端，rdp → 远程桌面，未知值回落终端', () => {
    expect(grantKindLabel('term')).toBe('终端');
    expect(grantKindLabel('rdp')).toBe('远程桌面');
    expect(grantKindLabel(null)).toBe('终端');
  });
});
