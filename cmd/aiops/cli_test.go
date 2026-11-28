// cli_test.go 覆盖主机侧离线子命令的参数解析与拒绝语义（契约 12.3 第 11/25
// 条）。评审 high：此前 `aiops break-glass ...` 与 `aiops admin reset ...`
// 会当成普通启动再起一个服务进程（不写审计、不改状态）。
package main

import (
	"strings"
	"testing"
	"time"

	"aiops/internal/store"
)

func TestParseOfflineCommand(t *testing.T) {
	cases := []struct {
		name    string
		argv    []string
		want    *offlineCommand
		wantErr string
	}{
		{"no args starts server", nil, nil, ""},
		{"single arg starts server", []string{"server"}, nil, ""},
		{
			"admin reset",
			[]string{"admin", "reset", "--user", "admin", "--reason", "locked out", "--confirm"},
			&offlineCommand{kind: "admin-reset", username: "admin", reason: "locked out", confirm: true},
			"",
		},
		{"admin reset without confirm still parses", []string{"admin", "reset", "--user", "admin", "--reason", "x"},
			&offlineCommand{kind: "admin-reset", username: "admin", reason: "x", confirm: false}, ""},
		{"admin reset without user", []string{"admin", "reset", "--confirm"}, nil, "--user"},
		{"admin reset without reason", []string{"admin", "reset", "--user", "admin", "--confirm"}, nil, "--reason"},
		{"bare admin must not start server", []string{"admin"}, nil, "missing subcommand"},
		{"bare user must not start server", []string{"user"}, nil, "missing subcommand"},
		{"bare sessions must not start server", []string{"sessions"}, nil, "missing subcommand"},
		{"bare audit must not start server", []string{"audit"}, nil, "missing subcommand"},
		{"unknown admin subcommand", []string{"admin", "nuke"}, nil, "unknown admin subcommand"},
		{
			"break-glass",
			[]string{"break-glass", "--action", "approve", "--approval-id", "ap-1", "--reason", "recover", "--confirm"},
			&offlineCommand{kind: "break-glass", approvalID: "ap-1", reason: "recover", confirm: true},
			"",
		},
		{"break-glass unknown action", []string{"break-glass", "--action", "deny", "--approval-id", "ap-1", "--reason", "x"},
			nil, "unsupported action"},
		{"break-glass missing approval id", []string{"break-glass", "--reason", "x", "--confirm"}, nil, "--approval-id"},
		{"break-glass missing reason", []string{"break-glass", "--approval-id", "ap-1", "--confirm"}, nil, "--reason"},
		{
			"user invite full",
			[]string{"user", "invite", "--username", "bob", "--email", "bob@example.com", "--role", "operator",
				"--display-name", "Bob", "--ttl", "45m", "--reason", "no smtp", "--confirm"},
			&offlineCommand{kind: "user-invite", username: "bob", email: "bob@example.com",
				role: store.RoleOperator, displayName: "Bob", ttl: 45 * time.Minute, reason: "no smtp", confirm: true},
			"",
		},
		{"user invite defaults", []string{"user", "invite", "--username", "bob", "--email", "b@e.co", "--role", "auditor", "--reason", "x"},
			&offlineCommand{kind: "user-invite", username: "bob", email: "b@e.co", role: store.RoleAuditor, ttl: 30 * time.Minute, reason: "x"}, ""},
		{"user invite without username", []string{"user", "invite", "--email", "b@e.co", "--role", "auditor", "--reason", "x"},
			nil, "--username"},
		{"user invite without email", []string{"user", "invite", "--username", "b", "--role", "auditor", "--reason", "x"},
			nil, "--email"},
		{"user invite without role", []string{"user", "invite", "--username", "b", "--email", "b@e.co", "--reason", "x"},
			nil, "--role"},
		{"user invite without reason", []string{"user", "invite", "--username", "b", "--email", "b@e.co", "--role", "auditor"},
			nil, "--reason"},
		{"unknown user subcommand", []string{"user", "promote", "--username", "b"}, nil, "unknown user subcommand"},
		{
			"sessions revoke-all",
			[]string{"sessions", "revoke-all", "--reason", "restored from backup", "--confirm"},
			&offlineCommand{kind: "sessions-revoke-all", reason: "restored from backup", confirm: true},
			"",
		},
		{"sessions revoke-all without reason", []string{"sessions", "revoke-all", "--confirm"}, nil, "--reason"},
		{"unknown sessions subcommand", []string{"sessions", "grant", "--reason", "x"}, nil, "unknown sessions subcommand"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseOfflineCommand(tc.argv)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if (got == nil) != (tc.want == nil) {
				t.Fatalf("cmd = %+v, want %+v", got, tc.want)
			}
			if got != nil && *got != *tc.want {
				t.Fatalf("cmd = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestOfflineCommandRequiresConfirm：缺 --confirm 时不得改变任何状态。
func TestOfflineCommandRequiresConfirm(t *testing.T) {
	var out strings.Builder
	code := runOfflineCommand(&offlineCommand{kind: "admin-reset", username: "admin"}, nil, &out)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "--confirm") {
		t.Fatalf("output = %q", out.String())
	}
}

// TestOfflineCommandUnknownKind：内部 kind 非法时退出码 2。
func TestOfflineCommandUnknownKind(t *testing.T) {
	var out strings.Builder
	code := runOfflineCommand(&offlineCommand{kind: "bogus", confirm: true}, nil, &out)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

// TestUserInviteRequiresConfirm：缺 --confirm 时不得创建任何账号。
func TestUserInviteRequiresConfirm(t *testing.T) {
	var out strings.Builder
	code := runOfflineCommand(&offlineCommand{kind: "user-invite", username: "bob",
		email: "b@e.co", role: store.RoleAdmin, ttl: 30 * time.Minute}, nil, &out)
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(out.String(), "--confirm") {
		t.Fatalf("output = %q", out.String())
	}
}

// TestUserInviteValidatesRoleAndTTL：非法角色/超限 TTL 在加载配置/连库之前
// 以退出码 2 + 中文说明拒绝，不触发任何外部副作用。
func TestUserInviteValidatesRoleAndTTL(t *testing.T) {
	cases := []struct {
		name     string
		cmd      *offlineCommand
		wantText string
	}{
		{"bad role", &offlineCommand{kind: "user-invite", role: "root", ttl: 30 * time.Minute, confirm: true}, "--role"},
		{"bad ttl", &offlineCommand{kind: "user-invite", role: store.RoleAdmin, ttl: 25 * time.Hour, confirm: true}, "--ttl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			if code := runOfflineCommand(tc.cmd, nil, &out); code != 2 {
				t.Fatalf("exit code = %d, want 2", code)
			}
			if !strings.Contains(out.String(), tc.wantText) {
				t.Fatalf("output = %q, want mentioning %q", out.String(), tc.wantText)
			}
		})
	}
}

// TestSessionsRevokeAllRequiresConfirmAndReason：缺 --confirm 或 --reason 时
// 不得删除任何会话（与 admin reset 同口径：参数错误不触发数据库访问）。
func TestSessionsRevokeAllRequiresConfirmAndReason(t *testing.T) {
	cases := []struct {
		name     string
		cmd      *offlineCommand
		wantText string
	}{
		{"missing confirm", &offlineCommand{kind: "sessions-revoke-all", reason: "x"}, "--confirm"},
		{"missing reason", &offlineCommand{kind: "sessions-revoke-all", confirm: true, reason: "  "}, "--reason"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			if code := runOfflineCommand(tc.cmd, nil, &out); code != 2 {
				t.Fatalf("exit code = %d, want 2 (output=%q)", code, out.String())
			}
			if !strings.Contains(out.String(), tc.wantText) {
				t.Fatalf("output = %q, want mentioning %q", out.String(), tc.wantText)
			}
		})
	}
}

// TestParseAuditAnchor：audit anchor 子命令解析（外部 anchor 导出入口）。
func TestParseAuditAnchor(t *testing.T) {
	got, err := parseOfflineCommand([]string{"audit", "anchor", "--out", "/tmp/a.jsonl"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got == nil || got.kind != "audit-anchor" || got.out != "/tmp/a.jsonl" {
		t.Fatalf("cmd = %+v", got)
	}
	if _, err := parseOfflineCommand([]string{"audit", "anchor"}); err == nil || !strings.Contains(err.Error(), "--out") {
		t.Fatalf("missing --out err = %v", err)
	}
	if _, err := parseOfflineCommand([]string{"audit", "verify"}); err == nil {
		t.Fatal("unknown audit subcommand must fail")
	}
}
