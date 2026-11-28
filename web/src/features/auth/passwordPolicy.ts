// 密码强度策略的前端即时校验（契约 12.6，与 internal/auth 的
// newPasswordWeakness 同口径）。
//
// 只做前端拿得到信息的规则：长度上下限、字母 + 数字、与用户名相同。常见
// 弱口令表不复制到前端（两份必然漂移）——以后端为准：提交被 400
// VALIDATION_FAILED 拒绝时，后端 message 就是具体中文原因，apiError 的
// describeFailure 直接透出（不再套「表单校验未通过」的笼统前缀）。

/** 新密码最小长度（字符数，internal/auth minPasswordLength）。 */
export const PASSWORD_MIN_LENGTH = 12;
/** bcrypt 明文上限按 UTF-8 字节计（internal/auth maxPasswordBytes）。 */
export const PASSWORD_MAX_BYTES = 72;

/** 与 ChangePasswordModal 既有实现同源：中文等多字节字符按字节数校验。 */
export function passwordByteLength(value: string): number {
  return new TextEncoder().encode(value).length;
}

// 后端用 unicode.IsLetter / unicode.IsDigit 判定字母与数字；前端用
// Unicode property escapes 对齐。IsDigit 只含十进制数字 Nd——数字用
// \p{Nd}（旧实现 \p{N} 会放行 ²/½/Ⅷ 这类 No/Nl 字符：前端放行、后端
// 拒绝，两次提交才见到后端原因）；IsLetter 含 L* 全部子类，\p{L} 一致。
const LETTER_RE = /\p{L}/u;
const DIGIT_RE = /\p{Nd}/u;

/**
 * 返回第一条不满足的中文原因；通过前端可判定的部分返回 null。
 *
 * 判定顺序与后端 newPasswordWeakness 一致（字节上限 → 最小长度 →
 * 字母数字 → 用户名），后端还校验弱口令表，这里不做（见文件头注释）。
 * username 传空/undefined 时跳过用户名比较（如邀请页拿不到底账）。
 */
export function passwordPolicyError(value: string, username?: string): string | null {
  if (passwordByteLength(value) > PASSWORD_MAX_BYTES) {
    return `密码长度不能超过 ${PASSWORD_MAX_BYTES} 字节（中文等字符按 UTF-8 字节计）`;
  }
  if ([...value].length < PASSWORD_MIN_LENGTH) {
    return `密码长度至少 ${PASSWORD_MIN_LENGTH} 个字符`;
  }
  if (!LETTER_RE.test(value) || !DIGIT_RE.test(value)) {
    return '密码需同时包含字母和数字';
  }
  if (username && value.toLowerCase() === username.toLowerCase()) {
    return '密码不能与用户名相同';
  }
  // 注：与后端的差异——Go 用 strings.EqualFold（Unicode 简单折叠，σ/Σ/ς
  // 互等），前端用 toLowerCase（默认大小写映射，最终 sigma ς 不与 σ 相
  // 等）。仅「含希腊最终 sigma 的用户名」这类极端输入可能前端放行、后端
  // 拒绝（后端兜底，只多一次提交）；JS 无内建 SimpleFold，逐字符折叠表
  // 的维护成本大于收益，不再对齐。
  return null;
}

/** AntD Form.Item 的 rules 片段：非空值交给 passwordPolicyError 判定。 */
export function passwordPolicyValidator(username?: string): {
  validator: (rule: unknown, value: string | undefined) => Promise<void>;
} {
  return {
    validator: (_rule, value: string | undefined) => {
      if (!value) {
        return Promise.resolve();
      }
      const error = passwordPolicyError(value, username);
      return error ? Promise.reject(new Error(error)) : Promise.resolve();
    },
  };
}
