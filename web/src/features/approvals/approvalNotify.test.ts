// approvalNotify 的纯逻辑单测（node 环境）：新待办判定、开关持久化、
// 通知文案口径、Notification 静默降级。浏览器 API 用 vi.stubGlobal 注入。

import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  APPROVAL_NOTIFY_STORAGE_KEY,
  DEFAULT_APPROVAL_NOTIFY_ENABLED,
  approvalNotificationContent,
  decideApprovalNotify,
  notificationSupported,
  playNotifyChime,
  readNotifyEnabled,
  showApprovalNotification,
  writeNotifyEnabled,
  type NotifyPreferenceStorage,
} from './approvalNotify';

function makeStorage(initial: Record<string, string> = {}): NotifyPreferenceStorage & {
  map: Map<string, string>;
} {
  const map = new Map(Object.entries(initial));
  return {
    map,
    getItem: (key) => map.get(key) ?? null,
    setItem: (key, value) => {
      map.set(key, value);
    },
  };
}

const failingStorage: NotifyPreferenceStorage = {
  getItem: () => {
    throw new Error('SecurityError');
  },
  setItem: () => {
    throw new Error('SecurityError');
  },
};

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('decideApprovalNotify（新待办判定）', () => {
  it('新待办到达时应当通知：上一次与这一次的最新 id 不同', () => {
    expect(decideApprovalNotify('apr-1', 'apr-2')).toBe(true);
  });

  it('id 相同（队列无变化）不通知', () => {
    expect(decideApprovalNotify('apr-1', 'apr-1')).toBe(false);
  });

  it('尚未采样（上一次为 undefined）不通知——不为存量待办骚扰', () => {
    expect(decideApprovalNotify(undefined, 'apr-1')).toBe(false);
  });

  it('已采样且为空（上一次为 null）后新待办到达：通知（M1 回归锁）', () => {
    // 旧实现把「尚未采样」与「已采样为空」混用 null：队列从空到第一条
    // 待办时基线仍是 null、被当成首次采样而漏通知——最常见的场景。
    // 新语义里 null 基线表示「已采样且为空」，新待办到来必须通知。
    expect(decideApprovalNotify(null, 'apr-1')).toBe(true);
  });

  it('当前没有待审批（本次为 null）不通知', () => {
    expect(decideApprovalNotify('apr-1', null)).toBe(false);
    expect(decideApprovalNotify(null, null)).toBe(false);
    expect(decideApprovalNotify(undefined, null)).toBe(false);
  });
});

describe('开关持久化（localStorage，默认关）', () => {
  it('默认关闭：无存储/无键/非法值都回落 DEFAULT_APPROVAL_NOTIFY_ENABLED', () => {
    expect(DEFAULT_APPROVAL_NOTIFY_ENABLED).toBe(false);
    expect(readNotifyEnabled(null)).toBe(false);
    expect(readNotifyEnabled(makeStorage())).toBe(false);
    expect(readNotifyEnabled(makeStorage({ [APPROVAL_NOTIFY_STORAGE_KEY]: 'yes' }))).toBe(false);
  });

  it('写入后能读回；隐私模式存储抛异常时静默回落且不冒错', () => {
    const storage = makeStorage();
    writeNotifyEnabled(storage, true);
    expect(readNotifyEnabled(storage)).toBe(true);
    writeNotifyEnabled(storage, false);
    expect(readNotifyEnabled(storage)).toBe(false);
    expect(() => writeNotifyEnabled(failingStorage, true)).not.toThrow();
    expect(readNotifyEnabled(failingStorage)).toBe(false);
  });
});

describe('approvalNotificationContent（通知文案口径）', () => {
  it('命令审批：标题带「待审批」，正文只提示有待办（L4：命令不进通知正文）', () => {
    // 即使审批对象携带命令/目标，正文也不得包含（通知在锁屏可见）。
    const approval = {
      source: 'console' as const,
      command: 'systemctl restart nginx',
      server_name: 'web-01',
      requested_by_name: 'ops1',
    };
    const content = approvalNotificationContent(approval);
    expect(content.title).toContain('待审批');
    expect(content.body).toContain('待审批请求');
    // 通知在锁屏/共享屏幕可见：命令等敏感细节不得进正文。
    expect(content.body).not.toContain('systemctl restart nginx');
    expect(content.body).not.toContain('web-01');
    expect(content.body).not.toContain('ops1');
  });

  it('terminal/policy 审批按授权/门限申请口径，正文同样只提示有待办', () => {
    const terminal = approvalNotificationContent({ source: 'terminal' });
    expect(terminal.title).toContain('终端/桌面授权');
    const policy = approvalNotificationContent({ source: 'policy' });
    expect(policy.title).toContain('门限变更');
    expect(policy.body).toContain('待审批请求');
  });
});

describe('Notification 静默降级', () => {
  it('不支持 Notification API（node 环境）时 notificationSupported=false、发送=false', () => {
    expect(notificationSupported()).toBe(false);
    expect(showApprovalNotification('t', 'b')).toBe(false);
    expect(() => playNotifyChime()).not.toThrow();
  });

  it('权限未授予（denied/default）时不构造 Notification', () => {
    const ctor = vi.fn();
    vi.stubGlobal('Notification', Object.assign(ctor, { permission: 'denied' }));
    expect(showApprovalNotification('t', 'b')).toBe(false);
    expect(ctor).not.toHaveBeenCalled();
    vi.stubGlobal('Notification', Object.assign(ctor, { permission: 'default' }));
    expect(showApprovalNotification('t', 'b')).toBe(false);
    expect(ctor).not.toHaveBeenCalled();
  });

  it('权限已授予时发送通知并挂点击回调；构造抛错时静默返回 false', () => {
    const instances: FakeNotification[] = [];
    // vi.fn 的 mock 不能被 new（mock 是箭头包装），用真 class 模拟构造器。
    class FakeNotification {
      static permission: NotificationPermission = 'granted';
      onclick?: () => void;
      constructor(
        title: string,
        opts?: NotificationOptions,
      ) {
        instances.push(this);
        expect(title).toBe('t');
        expect(opts).toEqual({ body: 'b' });
      }
    }
    vi.stubGlobal('Notification', FakeNotification);
    // node 环境没有 window：notificationSupported 检查的是 window 上是否
    // 有 Notification，onclick 回调还会调 window.focus，一并 stub。
    const focus = vi.fn();
    vi.stubGlobal('window', { Notification: FakeNotification, focus });
    const onOpen = vi.fn();
    expect(showApprovalNotification('t', 'b', onOpen)).toBe(true);
    instances[0]?.onclick?.();
    expect(focus).toHaveBeenCalledTimes(1);
    expect(onOpen).toHaveBeenCalledTimes(1);

    class ThrowingNotification {
      static permission: NotificationPermission = 'granted';
      constructor() {
        throw new Error('not allowed');
      }
    }
    vi.stubGlobal('Notification', ThrowingNotification);
    vi.stubGlobal('window', { Notification: ThrowingNotification, focus });
    expect(showApprovalNotification('t', 'b')).toBe(false);
  });
});
