// password_test.go 覆盖新密码强度策略（契约 12.6）与离线重置密码的合规性。
package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestValidateNewPassword(t *testing.T) {
	strong := map[string]string{
		"合格密码":        "correct-horse-42",
		"恰好 12 字符":    "abcdef123456",
		"多字节 12 字符":   "újelszó-ez-pw-12",
		"与用户名前缀相同":    "alice-pass-42",
		"72 字节（含数字）":  strings.Repeat("x", 59) + "1234567890123",
		"弱表条目加强后缀则放行": "password-strong-42",
	}
	for name, pw := range strong {
		if err := ValidateNewPassword(pw, ""); err != nil {
			t.Errorf("%s (%q): err = %v, want nil", name, pw, err)
		}
	}

	weak := map[string]string{
		"空":            "",
		"1 个字符":        "x",
		"11 个字符":       "abcdef12345",
		"无数字":          "abcdefghijklmnop",
		"无字母":          "123456789012",
		"弱口令 password": "Password",
		"弱口令 123456":   "123456",
		"弱口令 qwerty":   "Qwerty",
		"弱口令 admin123": "admin123",
		"弱口令 iloveyou": "iloveyou",
	}
	for name, pw := range weak {
		err := ValidateNewPassword(pw, "")
		var perr *PasswordPolicyError
		if !errors.As(err, &perr) || perr.Reason == "" {
			t.Errorf("%s (%q): err = %v, want *PasswordPolicyError with reason", name, pw, err)
		}
	}

	// 12 位以上弱口令必须由弱口令表拦截（而不是长度规则——此前表里最长
	// 11 个字符，Password1234 这类「够长的一眼弱」全部漏放）。
	for _, pw := range []string{
		"Password1234", "qwerty123456", "adm1nadm1n12", "iloveyou1234",
		"welcome123456", "abcd1234abcd", "1qaz2wsx3edc", "letmein123456",
	} {
		err := ValidateNewPassword(pw, "")
		var perr *PasswordPolicyError
		if !errors.As(err, &perr) {
			t.Errorf("%q: err = %v, want *PasswordPolicyError", pw, err)
			continue
		}
		if !strings.Contains(perr.Reason, "常见弱口令") {
			t.Errorf("%q: reason = %q, want 常见弱口令 (not the length rule)", pw, perr.Reason)
		}
	}

	// 与用户名全等（忽略大小写）被拒；仅前缀相同放行。用户名带数字，
	// 排除「无数字」规则抢先拦截的干扰。
	if err := ValidateNewPassword("LongUsername42", "longusername42"); err == nil {
		t.Error("password equal to username (case-insensitive) must be rejected")
	}
	if err := ValidateNewPassword("longusername42-extra", "longusername42"); err != nil {
		t.Errorf("username-prefixed password: err = %v, want nil", err)
	}

	// 用户名为空（HTTP 兑换预检拿不到目标用户名）时跳过全等比较。
	if err := ValidateNewPassword("longusername42", ""); err != nil {
		t.Errorf("username comparison must be skipped for empty username: %v", err)
	}

	// 超过 72 字节（bcrypt 明文上限）拒绝：12 个 CJK 字符 36 字节可过，
	// 25 个 CJK 字符 75 字节不可过。
	if err := ValidateNewPassword(strings.Repeat("密", 25), ""); err == nil {
		t.Error("25-CJK-char password (75 bytes) must be rejected")
	}
	if err := ValidateNewPassword(strings.Repeat("密", 12)+"ab1", ""); err != nil {
		t.Errorf("12-CJK+3-ascii password (40 bytes): %v", err)
	}

	// 错误携带 ErrPasswordInvalid 语义：既有按该哨兵分支的调用方不受影响。
	err := ValidateNewPassword("x", "")
	if !errors.Is(err, ErrPasswordInvalid) {
		t.Fatalf("errors.Is(err, ErrPasswordInvalid) = false for %v", err)
	}
	if PasswordInvalidMessage(err) == "" {
		t.Fatal("PasswordInvalidMessage returned empty")
	}
	if PasswordInvalidMessage(errors.New("unrelated")) == "" {
		t.Fatal("non-policy error must still yield a fallback message")
	}
}

// TestGenerateResetPasswordMeetsPolicy：离线重置生成的密码必须满足与人工设置
// 相同的强度策略（契约 12.6），否则重置出来的密码无法通过改密后的校验口径。
func TestGenerateResetPasswordMeetsPolicy(t *testing.T) {
	for i := 0; i < 20; i++ {
		pw, err := GenerateResetPassword()
		if err != nil {
			t.Fatalf("GenerateResetPassword: %v", err)
		}
		if err := ValidateNewPassword(pw, ""); err != nil {
			t.Fatalf("generated password %q violates policy: %v", pw, err)
		}
	}
}
