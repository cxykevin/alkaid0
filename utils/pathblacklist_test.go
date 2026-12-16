package u

import "testing"

// TestIsSensitivePathName 验证与 provider/request/rules/reject.expr 对齐的敏感文件名判定。
// 旧实现（tree/search 各一份字面枚举）漏掉 .env 家族变体、密钥扩展名与 .git-credentials，
// 导致 search（自动批准工具）能读到 reject.expr 拒绝 read/edit 的文件。
func TestIsSensitivePathName(t *testing.T) {
	sensitive := []string{
		".env", ".env.local", ".env.production", ".env.staging", ".env.backup",
		".env.production.bak", ".ENV", ".Env.Test",
		"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
		"authorized_keys", "known_hosts", "credentials",
		".npmrc", ".pypirc", ".netrc", ".git-credentials", ".pgpass",
		"server.pem", "PRIVATE.KEY", "cert.crt", "bundle.p12", "sign.pfx",
		"app.der", "store.jks", "app.keystore",
	}
	for _, name := range sensitive {
		if !IsSensitivePathName(name) {
			t.Errorf("IsSensitivePathName(%q) = false, want true", name)
		}
	}

	notSensitive := []string{
		"", "main.go", "README.md", "environment.txt", ".envrc",
		".alkaid0-backup", "mycredentials.json", "public.pem.bak.txt",
		"keyboard.crt.old", "config", "secrets.md",
	}
	for _, name := range notSensitive {
		if IsSensitivePathName(name) {
			t.Errorf("IsSensitivePathName(%q) = true, want false", name)
		}
	}
}

// TestIsSensitivePath 覆盖整条路径判定（file 工具的 src/dst 是完整路径）：
// 需要同时识别任意深度的目录分量、扩展名与 Windows 反斜杠，且不误判普通路径。
func TestIsSensitivePath(t *testing.T) {
	sensitive := []string{
		".env", "./.env", "config/.env", "config\\.env.local", "deploy/.env.production.bak",
		".ssh", "deploy/.ssh", "deploy/.ssh/id_rsa", `C:\Users\u\.ssh\config`,
		".aws/credentials", ".kube/config", "id_ecdsa", "certs/server.pem",
		`CERTS\SERVER.PEM`, ".git-credentials", "nested/dir/.pgpass",
	}
	for _, p := range sensitive {
		if !IsSensitivePath(p) {
			t.Errorf("IsSensitivePath(%q) = false, want true", p)
		}
	}

	notSensitive := []string{
		"", "main.go", "config/app.toml", "docs/.envrc", "environment.txt",
		"mycredentials.json", "public.pem.bak.txt", "src/.alkaid0/temp/a.txt",
		"deploy/.sshrc", "keys/README.md",
	}
	for _, p := range notSensitive {
		if IsSensitivePath(p) {
			t.Errorf("IsSensitivePath(%q) = true, want false", p)
		}
	}
}
