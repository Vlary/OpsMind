import { describe, expect, it } from 'vitest';

import {
  describeChangePasswordFailure,
  describeFailure,
  describeInviteFailure,
  describeLoginFailure,
  failureFromError,
  isSyntheticInternalFailure,
  makeFailure,
} from './apiError';

// RBAC 走查 sprint 2：邀请落地页的创建者自兑换（SELF_REDEEM_FORBIDDEN）
// 必须显示中文可操作文案，不能回落后端英文原文。
describe('describeInviteFailure（RBAC sprint 2）', () => {
  it('SELF_REDEEM_FORBIDDEN：只显示中文，忽略后端英文 message', () => {
    expect(
      describeInviteFailure(
        makeFailure('SELF_REDEEM_FORBIDDEN', 'token cannot be redeemed by its creator'),
      ),
    ).toBe('邀请链接不能由创建者本人兑换，请让受邀者在自己的设备或网络打开');
  });

  it('其他错误码：沿用通用 describeFailure（与邀请页原行为一致）', () => {
    expect(describeInviteFailure(makeFailure('VALIDATION_FAILED', 'invalid email'))).toBe(
      describeFailure(makeFailure('VALIDATION_FAILED', 'invalid email')),
    );
  });
});

// 第 4 轮打磨：describeFailure 过滤后端通用 store 映射透传的同义 message
// （conflict / not found / …），只把有信息量的 message（如具体重名冲突）
// 拼进中文文案。

describe('describeFailure', () => {
  it('CONFLICT + 通用同义 message "conflict"：只显示中文兜底，不拼无效后缀', () => {
    expect(describeFailure(makeFailure('CONFLICT', 'conflict'))).toBe(
      '资源冲突或当前状态不允许该操作',
    );
  });

  it('CONFLICT + 具体 message：中文兜底括号内展示具体冲突字段', () => {
    expect(describeFailure(makeFailure('CONFLICT', '服务器名称已存在'))).toBe(
      '资源冲突或当前状态不允许该操作（服务器名称已存在）',
    );
  });

  it('NOT_FOUND + 通用 message "not found"：同义过滤后不拼接', () => {
    expect(describeFailure(makeFailure('NOT_FOUND', 'not found'))).toBe('资源不存在');
  });

  it('未知错误码：有信息量 message 直接展示', () => {
    expect(describeFailure(makeFailure('SOME_NEW_CODE', 'upstream says no'))).toBe(
      'upstream says no',
    );
  });

  it('未知错误码 + 通用 message：兜底「请求失败」', () => {
    expect(describeFailure(makeFailure('SOME_NEW_CODE', 'request failed'))).toBe('请求失败');
  });

  it('空 message 回退中文文案', () => {
    expect(describeFailure(makeFailure('INTERNAL', ''))).toBe('服务器内部错误');
  });

  it('NETWORK_ERROR 的中文 message 不重复拼接（第 11 轮 low）', () => {
    // 网络层 TypeError 归一后 message 就是中文映射本身；若再拼 detail
    // 会显示「网络异常…（网络异常…）」。
    const message = '网络异常，请检查连接后重试';
    expect(describeFailure(makeFailure('NETWORK_ERROR', message))).toBe(message);
    expect(describeFailure(makeFailure('NETWORK_ERROR', ''))).toBe(message);
    // 代理层 502 仍保留 HTTP 细节。
    expect(describeFailure(makeFailure('NETWORK_ERROR', 'HTTP 502 Bad Gateway'))).toBe(
      '网络异常，请检查连接后重试（HTTP 502 Bad Gateway）',
    );
  });
});

// 第 6 轮打磨：后端连接测试失败已透出底层原因（dial 拒绝、无法打开
// 数据库文件等），describeFailure 必须把这类 informative message 拼进
// 中文文案；而 AUTH_INVALID 的固定 message（invalid credentials）与
// 修复前遗留的裸兜底短语没有信息量，不拼进文案。
describe('describeFailure 连接测试与凭据错误（第 6 轮）', () => {
  it('AUTH_INVALID + "invalid credentials"：登录失败只显示中文，不混入英文', () => {
    expect(describeFailure(makeFailure('AUTH_INVALID', 'invalid credentials'))).toBe(
      '用户名或密码错误',
    );
  });

  it('SERVER_TEST_FAILED + SSH 通道带底层原因：标题按通道，括号内透出真实原因', () => {
    expect(
      describeFailure(
        makeFailure(
          'SERVER_TEST_FAILED',
          'ssh connection test failed: sshx: dial [127.0.0.1]:1: dial tcp 127.0.0.1:1: connect: connection refused',
        ),
      ),
    ).toBe(
      'SSH 连接测试失败（sshx: dial [127.0.0.1]:1: dial tcp 127.0.0.1:1: connect: connection refused）',
    );
  });

  it('SERVER_TEST_FAILED + WinRM 通道：标题按通道（二期 2.7 双通道同码）', () => {
    expect(
      describeFailure(
        makeFailure('SERVER_TEST_FAILED', 'winrm connection test failed: 401 Unauthorized'),
      ),
    ).toBe('WinRM 连接测试失败（401 Unauthorized）');
  });

  // p2 sprint 3：后端 message 升级为「通道前缀: 中文分类短语；原因：<底层>」
  // ——通道前缀剥掉后，括号内从中文分类短语开始，不再出现英文前缀重复。
  it('SERVER_TEST_FAILED + p2 sprint 3 中文分类 message：括号内以中文短语开头', () => {
    expect(
      describeFailure(
        makeFailure(
          'SERVER_TEST_FAILED',
          'ssh connection test failed: 无法连接 127.0.0.1:1：连接被拒绝（端口未开放或被防火墙拦截）；原因：sshx: dial [127.0.0.1]:1: dial tcp 127.0.0.1:1: connect: connection refused',
        ),
      ),
    ).toBe(
      'SSH 连接测试失败（无法连接 127.0.0.1:1：连接被拒绝（端口未开放或被防火墙拦截）；原因：sshx: dial [127.0.0.1]:1: dial tcp 127.0.0.1:1: connect: connection refused）',
    );
    expect(
      describeFailure(
        makeFailure(
          'SERVER_TEST_FAILED',
          'winrm connection test failed: 无法连接 127.0.0.1:5985：连接被拒绝（端口未开放或被防火墙拦截）；原因：winrmx: run command: ntlm: negotiate message encryption: dial tcp 127.0.0.1:5985: connect: connection refused',
        ),
      ),
    ).toBe(
      'WinRM 连接测试失败（无法连接 127.0.0.1:5985：连接被拒绝（端口未开放或被防火墙拦截）；原因：winrmx: run command: ntlm: negotiate message encryption: dial tcp 127.0.0.1:5985: connect: connection refused）',
    );
  });

  it('SERVER_TEST_FAILED + 无通道前缀的 message：退回通用文案并透出原因', () => {
    expect(describeFailure(makeFailure('SERVER_TEST_FAILED', 'dial timeout'))).toBe(
      '服务器连接测试失败（dial timeout）',
    );
  });

  // 三期 p3 sprint 1：网络设备（device_kind=network_device）连接测试同用
  // SERVER_TEST_FAILED，message 前缀 "network device connection test
  // failed: …"（netcli 探针）。修复前弹窗显示「服务器连接测试失败
  // （network device connection test failed: 无法连接 …）」——标题未按
  // 通道、前缀未剥离。走查原文（wt-netdev，127.0.0.1:18099 拒绝）。
  it('SERVER_TEST_FAILED + 网络设备通道：标题「网络设备连接测试失败」且剥离英文前缀（p3 sprint 1）', () => {
    expect(
      describeFailure(
        makeFailure(
          'SERVER_TEST_FAILED',
          'network device connection test failed: 无法连接 127.0.0.1:18099：连接被拒绝（端口未开放或被防火墙拦截）；原因：netdev: ssh handshake: sshx: dial tcp 127.0.0.1:18099: connect: connection refused',
        ),
      ),
    ).toBe(
      '网络设备连接测试失败（无法连接 127.0.0.1:18099：连接被拒绝（端口未开放或被防火墙拦截）；原因：netdev: ssh handshake: sshx: dial tcp 127.0.0.1:18099: connect: connection refused）',
    );
  });

  it('SERVER_TEST_FAILED + 网络设备裸前缀（无原因）：只显示通道化标题', () => {
    expect(
      describeFailure(makeFailure('SERVER_TEST_FAILED', 'network device connection test failed')),
    ).toBe('网络设备连接测试失败');
  });

  it('SERVER_TEST_FAILED + 裸兜底短语：同义过滤后只显示通道化中文标题', () => {
    expect(describeFailure(makeFailure('SERVER_TEST_FAILED', 'ssh connection test failed'))).toBe(
      'SSH 连接测试失败',
    );
  });

  it('DATABASE_TEST_FAILED + 带底层原因的 message：透出 sqlite 打不开文件', () => {
    expect(
      describeFailure(
        makeFailure(
          'DATABASE_TEST_FAILED',
          'database connection test failed: unable to open database file (14)',
        ),
      ),
    ).toBe('数据库连接测试失败（unable to open database file (14)）');
  });

  it('DATABASE_TEST_FAILED + 中文分类短语：剥离英文通道前缀，无中英重复（p2 sprint 5）', () => {
    expect(
      describeFailure(
        makeFailure(
          'DATABASE_TEST_FAILED',
          'database connection test failed: 无法连接 127.0.0.1:6399：连接被拒绝（端口未开放或被防火墙拦截）；原因：dial tcp 127.0.0.1:6399: connect: connection refused',
        ),
      ),
    ).toBe(
      '数据库连接测试失败（无法连接 127.0.0.1:6399：连接被拒绝（端口未开放或被防火墙拦截）；原因：dial tcp 127.0.0.1:6399: connect: connection refused）',
    );
  });

  it('SSH_EXEC_FAILED + 裸兜底短语：同义过滤后只显示中文', () => {
    expect(describeFailure(makeFailure('SSH_EXEC_FAILED', 'ssh command failed'))).toBe(
      '远程命令执行失败',
    );
  });

  it('SSH_EXEC_FAILED + 带原因的 message：透出真实原因', () => {
    expect(
      describeFailure(makeFailure('SSH_EXEC_FAILED', 'ssh command failed: handshake failed')),
    ).toBe('远程命令执行失败（ssh command failed: handshake failed）');
  });
});

// 冲刺 2 打磨：AUTH_RATE_LIMITED 的固定 message（too many login attempts，
// 后端 auth_handlers.go）没有额外信息量，且错误码已在 description 小字保留，
// 登录限流提示标题不再混入英文短语（与第 6 轮 invalid credentials 同构）。
describe('describeFailure 登录限流提示（冲刺 2）', () => {
  it('AUTH_RATE_LIMITED + "too many login attempts"：标题只显示中文', () => {
    expect(describeFailure(makeFailure('AUTH_RATE_LIMITED', 'too many login attempts'))).toBe(
      '登录尝试过于频繁，请稍后再试',
    );
  });
});

// 冲刺 2 第 2 轮打磨：改密弹窗没有用户名字段，AUTH_INVALID 在改密场景
// 必然来自旧密码校验失败，按场景改写为「旧密码不正确」；通用映射
// CODE_MESSAGES.AUTH_INVALID 维持「用户名或密码错误」不变（其他场景仍走
// describeFailure）。
describe('describeChangePasswordFailure 改密场景（冲刺 2 第 2 轮）', () => {
  it('AUTH_INVALID + "invalid credentials"：改密场景显示「旧密码不正确」', () => {
    expect(describeChangePasswordFailure(makeFailure('AUTH_INVALID', 'invalid credentials'))).toBe(
      '旧密码不正确',
    );
  });

  it('AUTH_INVALID + 带信息量 message：括号内保留底层原因', () => {
    expect(
      describeChangePasswordFailure(makeFailure('AUTH_INVALID', 'old password mismatch: x')),
    ).toBe('旧密码不正确（old password mismatch: x）');
  });

  it('通用映射不受影响：describeFailure(AUTH_INVALID) 仍为「用户名或密码错误」', () => {
    expect(describeFailure(makeFailure('AUTH_INVALID', 'invalid credentials'))).toBe(
      '用户名或密码错误',
    );
  });

  it('改密场景其他错误码走默认渲染', () => {
    expect(
      describeChangePasswordFailure(makeFailure('AUTH_RATE_LIMITED', 'too many login attempts')),
    ).toBe('登录尝试过于频繁，请稍后再试');
    expect(describeChangePasswordFailure(makeFailure('VALIDATION_FAILED', ''))).toBe(
      '表单校验未通过',
    );
  });
});

// 00012 多用户：登录页用户名与密码都可输入，服务端对「用户不存在 /
// 已停用 / 密码错误」统一返回 AUTH_INVALID；前端文案必须不区分这几类
// 失败，否则会变成账号枚举通道。
describe('describeLoginFailure 登录场景（00012 RBAC）', () => {
  it('AUTH_INVALID + "invalid credentials"：统一显示「用户名或密码错误」', () => {
    expect(describeLoginFailure(makeFailure('AUTH_INVALID', 'invalid credentials'))).toBe(
      '用户名或密码错误',
    );
  });

  it('AUTH_INVALID 携带任何底层 message：不拼接、不区分用户不存在与密码错误', () => {
    expect(describeLoginFailure(makeFailure('AUTH_INVALID', 'auth backend says: nope'))).toBe(
      '用户名或密码错误',
    );
    expect(describeLoginFailure(makeFailure('AUTH_INVALID', 'user not found'))).toBe(
      '用户名或密码错误',
    );
  });

  it('登录场景其他错误码走默认渲染', () => {
    expect(describeLoginFailure(makeFailure('AUTH_RATE_LIMITED', 'too many login attempts'))).toBe(
      '登录尝试过于频繁，请稍后再试',
    );
    expect(describeLoginFailure(makeFailure('INTERNAL', ''))).toBe('服务器内部错误');
  });

  it('与改密场景互不影响：describeChangePasswordFailure(AUTH_INVALID) 仍为「旧密码不正确」', () => {
    expect(describeChangePasswordFailure(makeFailure('AUTH_INVALID', 'invalid credentials'))).toBe(
      '旧密码不正确',
    );
  });
});

// 冲刺 7 打磨：登出/改密后 queryClient.clear() 中止在途 me 查询，其失败
// 兜底为不带 requestId 的合成 INTERNAL；登录页据此把会话结束视为预期态，
// 不再渲染「服务器内部错误」横幅。后端真实 INTERNAL 必带 request_id。
describe('isSyntheticInternalFailure（冲刺 7）', () => {
  it('makeFailure 兜底（空响应/中止）造出的 INTERNAL 无 requestId：是合成失败', () => {
    expect(isSyntheticInternalFailure(makeFailure('INTERNAL', 'empty me response'))).toBe(true);
    expect(isSyntheticInternalFailure(makeFailure('INTERNAL', '请求失败'))).toBe(true);
  });

  it('failureFromError 对非契约错误值（如 AbortError）兜底为合成 INTERNAL', () => {
    expect(isSyntheticInternalFailure(failureFromError(undefined))).toBe(true);
    expect(isSyntheticInternalFailure(failureFromError('boom'))).toBe(true);
  });

  it('带 requestId 的 INTERNAL 来自后端契约（body.request_id 或 X-Request-ID）：不是合成失败', () => {
    expect(
      isSyntheticInternalFailure({
        ...makeFailure('INTERNAL', 'db unavailable'),
        requestId: 'req-abc123',
      }),
    ).toBe(false);
  });

  it('其他错误码与登录页排除规则（AUTH_REQUIRED）无关：一律不是合成 INTERNAL', () => {
    expect(isSyntheticInternalFailure(makeFailure('AUTH_REQUIRED', 'login required'))).toBe(false);
    expect(isSyntheticInternalFailure(makeFailure('NETWORK_ERROR', 'HTTP 502'))).toBe(false);
  });
});

// 第 9 轮走查 low：未配置 SMTP 时创建用户/重置密码恒 503。错误块必须
// 告诉管理员要配置哪些环境变量（而不是只显示通用中文句 + 后端英文 detail）；
// 密码策略批（契约 12.6）起再补第二条出路：主机侧 aiops user invite 离线建号。
describe('DELIVERY_UNAVAILABLE 可操作指引（第 9 轮）', () => {
  it('给出 AIOPS_SMTP_* 配置项与 aiops user invite 两条出路，不再拼接后端英文原文', () => {
    const text = describeFailure(
      makeFailure('DELIVERY_UNAVAILABLE', 'no delivery channel available'),
    );
    expect(text).toContain('AIOPS_SMTP_HOST');
    expect(text).toContain('AIOPS_SMTP_PORT');
    expect(text).toContain('AIOPS_SMTP_FROM');
    expect(text).toContain('aiops user invite');
    expect(text).not.toContain('no delivery channel available');
    expect(text).not.toContain('delivery unavailable');
  });

  it('投递失败（invite/reset delivery failed）同样只显示中文指引', () => {
    const expected = describeFailure(
      makeFailure('DELIVERY_UNAVAILABLE', 'no delivery channel available'),
    );
    expect(
      describeFailure(
        makeFailure(
          'DELIVERY_UNAVAILABLE',
          'invite delivery failed; the user was not created, retry is safe',
        ),
      ),
    ).toBe(expected);
    expect(
      describeFailure(
        makeFailure(
          'DELIVERY_UNAVAILABLE',
          'reset delivery failed; no session was revoked, retry is safe',
        ),
      ),
    ).not.toContain('retry is safe');
  });
});

// 密码策略批（契约 12.6）：后端把密码强度校验失败的具体中文原因放进
// 400 VALIDATION_FAILED 的 message，前端不再套「表单校验未通过（…）」
// 的笼统前缀，直接透出后端原因（弱口令表不复制到前端，以后端为准）。
// 审批减负批修正：只有面向用户的 message（含中日韩文字 / 以「新密码」
// 开头）才直接透出——后端 273 处校验失败几乎全是英文技术报错，原样
// 上屏恢复「表单校验未通过（原因）」格式。
describe('VALIDATION_FAILED 透出后端具体原因（密码策略批）', () => {
  it('带具体原因的 message 直接展示，不加笼统前缀', () => {
    expect(
      describeFailure(makeFailure('VALIDATION_FAILED', '新密码不满足强度策略：长度至少 12 个字符')),
    ).toBe('新密码不满足强度策略：长度至少 12 个字符');
    expect(describeFailure(makeFailure('VALIDATION_FAILED', '新密码不能与当前密码相同'))).toBe(
      '新密码不能与当前密码相同',
    );
  });

  it('英文技术报错不透出原样：恢复「表单校验未通过（原因）」格式', () => {
    // 上一轮「有信息量就直接返回」的分支把 273 处英文校验报错（invalid
    // host / invalid email / approval id must be a uuid …）全量上屏了。
    expect(describeFailure(makeFailure('VALIDATION_FAILED', 'invalid email'))).toBe(
      '表单校验未通过（invalid email）',
    );
    expect(describeFailure(makeFailure('VALIDATION_FAILED', 'invalid host'))).toBe(
      '表单校验未通过（invalid host）',
    );
    expect(
      describeFailure(makeFailure('VALIDATION_FAILED', 'approval id must be a uuid')),
    ).toBe('表单校验未通过（approval id must be a uuid）');
  });

  it('含中日韩文字的 message 视为面向用户：直接透出', () => {
    expect(describeFailure(makeFailure('VALIDATION_FAILED', '服务器名称已存在'))).toBe(
      '服务器名称已存在',
    );
  });

  it('兜底短语（invalid argument / invalid request body）与空 message 仍回落中文映射', () => {
    expect(describeFailure(makeFailure('VALIDATION_FAILED', 'invalid argument'))).toBe(
      '表单校验未通过',
    );
    expect(describeFailure(makeFailure('VALIDATION_FAILED', 'invalid request'))).toBe(
      '表单校验未通过',
    );
    expect(describeFailure(makeFailure('VALIDATION_FAILED', 'invalid request body'))).toBe(
      '表单校验未通过',
    );
    expect(describeFailure(makeFailure('VALIDATION_FAILED', ''))).toBe('表单校验未通过');
  });
});

// 契约 12.8：admin/approver 邮箱冻结。后端 message 是英文长句，中文映射
// 已完整表达，不拼接。
describe('EMAIL_IMMUTABLE 中文文案（密码策略批）', () => {
  it('只显示中文说明，忽略后端英文 message', () => {
    expect(
      describeFailure(
        makeFailure(
          'EMAIL_IMMUTABLE',
          'email of admin/approver accounts cannot be changed; disable the account and create a new one',
        ),
      ),
    ).toBe('管理员与审批者账号的邮箱不可修改；如需更换，请停用该账号后重新创建');
  });
});
