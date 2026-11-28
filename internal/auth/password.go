package auth

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// generateBcrypt 集中 bcrypt 调用，便于在测试中观察成本参数。
func generateBcrypt(password []byte, cost int) ([]byte, error) {
	return bcrypt.GenerateFromPassword(password, cost)
}

// minPasswordLength 是设置新密码的字符数下限（契约 12.6）：此前只校验
// 非空与 72 字节上限，1 个字符也能设置。
const minPasswordLength = 12

// weakPasswords 是常见弱口令表（比较时忽略大小写）。小表内置即可：
// 目的是拦住「password/123456/qwerty」这类一眼弱的口令，不追求撞库全集。
var weakPasswords = map[string]struct{}{
	"password": {}, "password1": {}, "password123": {}, "passw0rd": {},
	"123456": {}, "1234567": {}, "12345678": {}, "123456789": {},
	"1234567890": {}, "123123": {}, "123321": {}, "111111": {},
	"000000": {}, "654321": {}, "666666": {}, "888888": {},
	"abc123": {}, "abc123456": {}, "a123456": {}, "a12345678": {},
	"qwerty": {}, "qwerty123": {}, "qazwsx": {}, "1qaz2wsx": {}, "1q2w3e4r": {},
	"asdfgh": {}, "zxcvbnm": {},
	"admin123": {}, "admin888": {}, "root123": {}, "toor": {},
	"iloveyou": {}, "letmein": {}, "welcome": {}, "welcome1": {},
	"monkey": {}, "dragon": {}, "master": {}, "sunshine": {},
	"princess": {}, "football": {}, "baseball": {}, "superman": {},
	"batman": {}, "trustno1": {}, "p@ssw0rd": {},
	// 12 位以上的常见弱口令：长度规则拦不住，只有弱口令表能拦（否则
	// Password1234、qwerty123456 这类「够长的一眼弱」全部放行）。
	"password1234": {}, "qwerty123456": {}, "adm1nadm1n12": {},
	"iloveyou1234": {}, "welcome123456": {}, "abcd1234abcd": {},
	"1qaz2wsx3edc": {}, "letmein123456": {},
}

// PasswordPolicyError 表示新密码不满足强度策略；Reason 是面向客户端的
// 中文说明，HTTP 层原样放进 400 响应的 message。
type PasswordPolicyError struct {
	Reason string
}

func (e *PasswordPolicyError) Error() string { return "auth: " + e.Reason }

// Unwrap 挂到 ErrPasswordInvalid：既有按 ErrPasswordInvalid 分支的错误
// 处理（HTTP 400、离线路径）无需改动即继续生效。
func (e *PasswordPolicyError) Unwrap() error { return ErrPasswordInvalid }

// PasswordInvalidMessage 提取密码强度错误里面向客户端的中文原因；非策略
// 错误（或无具体原因）回退通用文案。
func PasswordInvalidMessage(err error) string {
	var perr *PasswordPolicyError
	if errors.As(err, &perr) && perr.Reason != "" {
		return perr.Reason
	}
	return "新密码不满足强度策略"
}

// ValidateNewPassword 校验新密码强度（契约 12.6）：至少 12 个字符且不超过
// 72 字节（bcrypt 明文上限）、同时包含字母与数字、不得与用户名相同、不得
// 是常见弱口令（忽略大小写）。username 为空（如邀请兑换在拿到底账前做
// HTTP 预检）时跳过用户名比较。通过返回 nil，否则返回 *PasswordPolicyError。
func ValidateNewPassword(password, username string) error {
	if reason := newPasswordWeakness(password, username); reason != "" {
		return &PasswordPolicyError{Reason: reason}
	}
	return nil
}

// newPasswordWeakness 返回第一条不满足项的中文说明；通过返回空串。
func newPasswordWeakness(password, username string) string {
	if len(password) > maxPasswordBytes {
		return fmt.Sprintf("新密码不满足强度策略：长度不能超过 %d 字节", maxPasswordBytes)
	}
	if utf8.RuneCountInString(password) < minPasswordLength {
		return fmt.Sprintf("新密码不满足强度策略：长度至少 %d 个字符", minPasswordLength)
	}
	var hasLetter, hasDigit bool
	for _, r := range password {
		switch {
		case unicode.IsLetter(r):
			hasLetter = true
		case unicode.IsDigit(r):
			hasDigit = true
		}
	}
	if !hasLetter || !hasDigit {
		return "新密码不满足强度策略：必须同时包含字母和数字"
	}
	if username != "" && strings.EqualFold(password, username) {
		return "新密码不满足强度策略：不能与用户名相同"
	}
	if _, ok := weakPasswords[strings.ToLower(password)]; ok {
		return "新密码不满足强度策略：禁止使用常见弱口令"
	}
	return ""
}

// resetPasswordLength 是主机侧 aiops admin reset 生成的密码长度（≥16，
// 取 20 留出信息熵余量）。
const resetPasswordLength = 20

// GenerateResetPassword 为离线密码重置生成强随机密码：至少 16 位，必然
// 含大小写字母、数字与符号。字符集剔除易混字符（0/O/o、1/l/I）与引号、
// 反斜杠、管道、空格等会让终端复制粘贴出错的字符；$ ! * ? & # % 等常见
// shell 元字符保留——它们粘贴安全，剔除会把符号空间削得过小。
// crypto/rand 的 rand.Int 带拒绝采样，无模偏差。
func GenerateResetPassword() (string, error) {
	const (
		lower  = "abcdefghijkmnpqrstuvwxyz" // 无 l/o
		upper  = "ABCDEFGHJKLMNPQRSTUVWXYZ" // 无 I/O
		digits = "23456789"                 // 无 0/1
		symbol = "!#$%&*+,-.:?@_"
	)
	classes := []string{lower, upper, digits, symbol}
	all := lower + upper + digits + symbol
	pw := make([]byte, 0, resetPasswordLength)
	// 先保证每类至少一位，再补足到目标长度。
	for _, class := range classes {
		b, err := pickChar(class)
		if err != nil {
			return "", err
		}
		pw = append(pw, b)
	}
	for len(pw) < resetPasswordLength {
		b, err := pickChar(all)
		if err != nil {
			return "", err
		}
		pw = append(pw, b)
	}
	// Fisher-Yates 洗牌：否则「小写/大写/数字/符号」的前缀模式本身可预测。
	for i := len(pw) - 1; i > 0; i-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			return "", fmt.Errorf("auth: generate reset password: %w", err)
		}
		pw[i], pw[j.Int64()] = pw[j.Int64()], pw[i]
	}
	return string(pw), nil
}

// pickChar 从字符集中等概率取一个字符。
func pickChar(set string) (byte, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
	if err != nil {
		return 0, fmt.Errorf("auth: generate reset password: %w", err)
	}
	return set[n.Int64()], nil
}
