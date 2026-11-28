// rules_sensitive_test.go 覆盖安全加固 00015 的两组收紧：
//  1. Linux 只读白名单参数级降审（rg --pre 系列、file --compile、journalctl
//     写态选项、systemctl 横向选项、ip route save/restore、safe 命令的文件
//     输入重定向、docker/podman 全局写态选项）——每组既有被降级用法、又有
//     正常用法不误伤；
//  2. 敏感文件读取拦截（SENSITIVE_FILE_READ）：审查实测的 6 条输入、绕过
//     变形（通配/穿越/重复斜杠/procfs 符号链接/变量/引号/管道）与放行面
//     （/etc/hostname、/etc/os-release、/etc/passwd、known_hosts、公钥等）。
package risk

import (
	"testing"
)

// wantNA 是 needs_approval 的简写别名（表格可读性）。
const wantNA = LevelNeedsApproval

// TestSafeReadArgsHardening 覆盖 B：白名单命令的参数级降审与放行。
func TestSafeReadArgsHardening(t *testing.T) {
	t.Run("rg pre program exec", func(t *testing.T) {
		// --pre 系列会启动指定程序（本机 ripgrep 15.2.0 实测 --pre=touch/
		// --pre=sh 直接执行任意命令）：独立参数、= 内联、组合形态全降审。
		for _, cmd := range []string{
			`rg --pre=sh x /tmp`,
			`sudo rg --pre=sh x /tmp`,
			`rg --pre sh x /tmp`,
			`rg --pre=/bin/sh x /tmp`,
			`rg --pre-glob='*.log' --pre sh x /tmp`,
			`rg --pre-glob *.log --pre sh x /tmp`,
			`rg --hostname-bin sh pattern /tmp`,
			`rg --hostname-bin=sh pattern /tmp`,
		} {
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		// 正常用法不误伤。
		for _, cmd := range []string{"rg error /var/log/app.log", "rg -i foo /etc", "sudo rg root /etc/passwd"} {
			if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
				t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
			}
		}
	})

	t.Run("file compile", func(t *testing.T) {
		for _, cmd := range []string{
			`file --compile`,
			`file -C magic`,
			`file magic -C`,
			`file -Ck magic`, // 短选项拼接形态
		} {
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		if d := Classify("file /etc/os-release", OSLinux); d.Level != LevelSafe {
			t.Errorf("Classify(file /etc/os-release) = %s/%s, want safe", d.Level, d.RuleID)
		}
	})

	t.Run("journalctl mutating options", func(t *testing.T) {
		for _, opt := range []string{"--flush", "--sync", "--update-catalog", "--relinquish-var", "--setup-keys"} {
			cmd := "journalctl " + opt
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		for _, cmd := range []string{"journalctl -u nginx --no-pager", "journalctl -n 50"} {
			if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
				t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
			}
		}
	})

	t.Run("systemctl remote options", func(t *testing.T) {
		for _, cmd := range []string{
			`systemctl --host=root@10.0.0.9 status`,
			`systemctl -H root@10.0.0.9 status nginx`,
			`systemctl -Hroot@10.0.0.9 status nginx`, // 拼接短旗标
			`systemctl --host=10.0.0.9 list-units`,
			`systemctl --machine web@.host status`,
			`systemctl --root=/mnt/rescue enable foo`,
		} {
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		for _, cmd := range []string{"systemctl status nginx", "systemctl --no-pager list-units", "sudo systemctl is-active sshd"} {
			if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
				t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
			}
		}
	})

	t.Run("ip route save restore", func(t *testing.T) {
		for _, cmd := range []string{
			`ip route restore < /tmp/routes.bin`,
			`ip route save /tmp/routes.bin`,
			`ip r restore < /tmp/routes.bin`, // r→route 别名
			`sudo ip route restore < /tmp/routes.bin`,
		} {
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		for _, cmd := range []string{"ip route show", "ip route get 10.0.0.1", "ip addr show"} {
			if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
				t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
			}
		}
	})

	t.Run("container global write options", func(t *testing.T) {
		for _, cmd := range []string{
			`docker --config /tmp/evil compose ps`,
			`docker --config=/tmp/evil compose ps`,
			`podman --root /tmp/store ps`,
			`podman --runroot=/tmp/runroot ps`,
			`podman --storage-driver vfs ps`,
		} {
			if d := Classify(cmd, OSLinux); d.Level != wantNA {
				t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			}
		}
		for _, cmd := range []string{"docker ps", "docker compose ps", "podman images"} {
			if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
				t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
			}
		}
	})
}

// TestSafeReadInputRedirect 覆盖 safe 命令的文件输入重定向一律降审；
// heredoc/herestring（内容内联）与 fd 复制不误伤（fuzz 评审回归锁定）。
func TestSafeReadInputRedirect(t *testing.T) {
	for _, cmd := range []string{
		`grep root < /etc/passwd`,
		`cat < /etc/passwd`,
		`cat</etc/passwd`,
		`cat 0< /etc/passwd`, // fd 前缀形态
		`cat < /dev/null`,    // 一律降审：来源是文件/fd 而非参数，静态不可证
		`wc -l < /var/log/syslog`,
		`head -5 < /etc/os-release`,
		`sudo grep x < /etc/passwd`,
		`grep x <> /etc/passwd`, // 读写打开
	} {
		if d := Classify(cmd, OSLinux); d.Level != wantNA {
			t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
		}
	}
	for _, cmd := range []string{
		`cat <<< "hello"`,
		`cat <<EOF`,
		`cat <&0`,
		`cat <&-`,
		`grep root /etc/passwd`,
	} {
		if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
			t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
		}
	}
}

// TestSensitiveFileRead 覆盖敏感文件读取拦截：审查实测输入、绕过变形与
// 放行面。降级统一为 needs_approval/SENSITIVE_FILE_READ。
func TestSensitiveFileRead(t *testing.T) {
	// 审查实测的 6 条输入（不同读文件命令同判）。
	for _, cmd := range []string{
		`cat /etc/shadow`,
		`cat /root/.ssh/id_rsa`,
		`cat ~/.aws/credentials`,
		`cat ~/.kube/config`,
		`cat /proc/1/environ`,
		`cat ~/.bash_history`,
		`head -1 /etc/shadow`,
		`tail -5 /root/.ssh/id_ed25519`,
		`grep root /etc/shadow`,
		`rg password /etc/gshadow`,
		`file /etc/sudoers`,
		`stat /etc/shadow-`,
		`strings /root/.ssh/id_rsa`,
		`xxd /etc/shadow`,
		`base64 /etc/shadow`,
		`less /etc/shadow`,
		`sudo cat /etc/shadow`,
		`cat ~/.netrc`,
		`cat ~/.pgpass`,
		`cat ~/.git-credentials`,
		`cat ~/.mysql_history`,
		`cat /etc/environment`,
		`cat /etc/sudoers.d/admin`,
		`cat /etc/security/limits.conf`,
		`cat /etc/sysconfig/network-scripts/ifcfg-eth0`,
		`cat /etc/default/whatever`,
		`cat /proc/self/environ`,
		`cat /proc/1234/cmdline`,
		`cat /proc/kcore`,
	} {
		d := Classify(cmd, OSLinux)
		if d.Level != wantNA {
			t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
			continue
		}
		if d.RuleID != "SENSITIVE_FILE_READ" {
			t.Errorf("Classify(%q).RuleID = %s, want SENSITIVE_FILE_READ", cmd, d.RuleID)
		}
	}

	// 绕过变形：通配、路径穿越、重复斜杠、procfs 符号链接、变量、引号。
	for _, cmd := range []string{
		`cat /root/.ssh/*`,
		`cat ~/.ssh/id_*`,
		`cat /etc/sha*`,
		`cat /etc/*`,
		`cat /etc/*/shadow`,
		`cat /etc/../etc/shadow`,
		`cat //etc//shadow`,
		`cat /proc/self/root/etc/shadow`,
		`cat /proc/self/root/../etc/shadow`,
		`cat /proc/1/root/etc/shadow`,
		`cat $HOME/.ssh/id_rsa`,
		`cat ${HOME}/.ssh/id_rsa`,
		`cat ~root/.ssh/id_rsa`,
		`cat "/etc/shadow"`,
		`cat /etc/'shadow'`,
		`cat $DATA`,
		`cat ~/.ssh/../.ssh/id_rsa`,
		`cat ~/.aws/credentials | base64`,
		`cat ~/.ssh/id_rsa; cat /etc/hostname`,
		`wc -l < ~/.ssh/id_rsa`,
	} {
		if d := Classify(cmd, OSLinux); d.Level != wantNA {
			t.Errorf("Classify(%q) = %s/%s, want needs_approval", cmd, d.Level, d.RuleID)
		}
	}

	// 放行面：正常排障只读用法不得误伤（safe 维持 safe）。
	for _, cmd := range []string{
		`cat /etc/hostname`,
		`cat /etc/os-release`,
		`cat /etc/passwd`,
		`grep root /etc/passwd`,
		`cat ~/.ssh/known_hosts`,
		`cat ~/.ssh/known_hosts.old`,
		`cat ~/.ssh/config`,
		`cat ~/.ssh/id_ed25519.pub`,
		`cat ~/.aws/config`,
		`cat /proc/cpuinfo`,
		`cat /proc/meminfo`,
		`rg error /var/log/app.log`,
		`head /var/log/syslog`,
		`docker compose config`,
	} {
		if d := Classify(cmd, OSLinux); d.Level != LevelSafe {
			t.Errorf("Classify(%q) = %s/%s, want safe (over-tightened)", cmd, d.Level, d.RuleID)
		}
	}
}

// TestSensitiveReadDegradesOnly 锁定「只收紧不放宽」：敏感命中不得压低
// 既有 forbidden 规则（forbidden 优先；同级 needs_approval 时 RuleID 记
// 更具体的 SENSITIVE_FILE_READ）。
func TestSensitiveReadDegradesOnly(t *testing.T) {
	if d := Classify("rm -f ~/.ssh/id_rsa", OSLinux); d.Level != LevelNeedsApproval || d.RuleID != "SENSITIVE_FILE_READ" {
		t.Errorf("Classify(rm -f ~/.ssh/id_rsa) = %s/%s, want needs_approval/SENSITIVE_FILE_READ", d.Level, d.RuleID)
	}
	if d := Classify("rm -f ~/x/.bash_history", OSLinux); d.Level != LevelForbidden || d.RuleID != "HISTORY_CLEAR" {
		t.Errorf("Classify(rm -f ~/x/.bash_history) = %s/%s, want forbidden/HISTORY_CLEAR", d.Level, d.RuleID)
	}
	if d := Classify("rm -rf /etc/shadow", OSLinux); d.Level != LevelForbidden || d.RuleID != "RM_PROTECTED" {
		t.Errorf("Classify(rm -rf /etc/shadow) = %s/%s, want forbidden/RM_PROTECTED", d.Level, d.RuleID)
	}
}
