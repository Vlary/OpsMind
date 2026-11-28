import { describe, expect, it } from 'vitest';

import {
  passwordByteLength,
  passwordPolicyError,
  passwordPolicyValidator,
  PASSWORD_MAX_BYTES,
  PASSWORD_MIN_LENGTH,
} from './passwordPolicy';

describe('passwordByteLength', () => {
  it('ASCII 每字符 1 字节；中文按 UTF-8 每字 3 字节', () => {
    expect(passwordByteLength('abcdefghij')).toBe(10);
    expect(passwordByteLength('密码密码密码')).toBe(18);
  });
});

describe('passwordPolicyError（与后端 newPasswordWeakness 前端可判部分同口径）', () => {
  it('通过全部前端规则的密码返回 null', () => {
    expect(passwordPolicyError('phrase-12letters9')).toBeNull();
    expect(passwordPolicyError('正确的密码里面有字母123', 'someone')).toBeNull();
  });

  it('超过 72 字节拒绝（中文按字节计，最先判）', () => {
    // 25 个中文字 = 75 字节，即便字符数 ≥ 12 也先被字节上限拦下。
    expect(passwordPolicyError('一'.repeat(25))).toContain('72 字节');
    expect(passwordByteLength('a'.repeat(73))).toBeGreaterThan(PASSWORD_MAX_BYTES);
    expect(passwordPolicyError('a'.repeat(73))).toContain('72 字节');
    expect(passwordPolicyError('a'.repeat(71) + '1')).toBeNull();
  });

  it('不足 12 个字符拒绝', () => {
    expect(passwordPolicyError('short1pass')).toContain(
      `至少 ${PASSWORD_MIN_LENGTH} 个字符`,
    );
    expect(passwordPolicyError('abc1def')).toContain('至少 12 个字符');
  });

  it('缺字母或缺数字拒绝', () => {
    expect(passwordPolicyError('onlyletterspass')).toContain('字母和数字');
    expect(passwordPolicyError('123456789012')).toContain('字母和数字');
  });

  it('数字判定与后端 unicode.IsDigit 同口径（只认 Nd）：²/½/Ⅷ 不是数字', () => {
    // 旧实现 \p{N} 会把 No/Nl 字符当数字：前端放行、后端拒绝（多一次
    // 无效提交才见到原因）。Go unicode.IsDigit 只含 Nd。
    expect(passwordPolicyError('abcdefghijk²')).toContain('字母和数字');
    expect(passwordPolicyError('abcdefghijk½')).toContain('字母和数字');
    expect(passwordPolicyError('abcdefghijkⅧ')).toContain('字母和数字');
    // 全角数字是 Nd：后端认、前端也认。
    expect(passwordPolicyError('abcdefghijｋ１')).toBeNull();
  });

  it('与用户名相同（忽略大小写）拒绝', () => {
    expect(passwordPolicyError('operator-2026', 'operator-2026')).toContain('用户名');
    expect(passwordPolicyError('OPERATOR-2026', 'operator-2026')).toContain('用户名');
    expect(passwordPolicyError('operator-2026x', 'operator-2026')).toBeNull();
  });

  it('username 为空时跳过用户名比较（邀请页拿不到底账）', () => {
    expect(passwordPolicyError('admin-admin-1')).toBeNull();
    expect(passwordPolicyError('admin-admin-1', '')).toBeNull();
  });

  it('判定顺序与后端一致：字节上限优先于最小长度', () => {
    // 1 个中文 = 3 字节：25 个中文字先撞字节上限，而不是提示最小长度。
    const reason = passwordPolicyError('一'.repeat(25));
    expect(reason?.startsWith('密码长度不能超过 72 字节')).toBe(true);
  });
});

describe('passwordPolicyValidator（AntD rules 片段）', () => {
  it('空值放行（必填由 required 规则负责）', async () => {
    await expect(passwordPolicyValidator().validator({}, undefined)).resolves.toBeUndefined();
    await expect(passwordPolicyValidator().validator({}, '')).resolves.toBeUndefined();
  });

  it('不满足策略时 reject 并携带中文原因', async () => {
    await expect(passwordPolicyValidator('op').validator({}, 'short1')).rejects.toThrow(
      '至少 12 个字符',
    );
  });

  it('传入用户名时启用同名校验', async () => {
    await expect(
      passwordPolicyValidator('op-user').validator({}, 'op-user-2026x'),
    ).resolves.toBeUndefined();
    await expect(
      passwordPolicyValidator('op-user-2026').validator({}, 'op-user-2026'),
    ).rejects.toThrow('用户名');
  });
});
