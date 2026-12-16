package u

import (
	"path/filepath"
	"regexp"
	"strings"
)

// IsSensitivePathName 判断路径分量（文件名）是否属于凭据/密钥类敏感文件。
//
// 为什么放在 utils：此前同一份黑名单在 tools/tools/tree 与 tools/tools/search
// 各复制了一份字面枚举，且与 provider/request/rules/reject.expr（read/edit 的
// 自动拒绝规则）不一致：
//
//   - reject.expr 用 \.env($|\.) 覆盖整个 .env 家族，而两处枚举只列了
//     .env / .env.local / .env.production / .env.development，
//     .env.staging、.env.backup、.env.prod 之类的变体照样被搜索出来；
//   - reject.expr 的扩展名家族（.pem/.key/.crt/.p12/.pfx/.der/.jks/.keystore）
//     在两处枚举里完全没有；
//   - .git-credentials、.pypirc 等同样缺失。
//
// search 属于自动批准工具（approve.expr），它的黑名单是唯一防线；一旦它比
// 审批规则更窄，就出现"规则拦得住、工具照读"的缺口。统一到这里，两处共用。
func IsSensitivePathName(name string) bool {
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)

	// .env 家族：.env、.env.local、.env.production.bak……（字面枚举必然漏）
	if lower == ".env" || strings.HasPrefix(lower, ".env.") {
		return true
	}

	switch lower {
	case ".npmrc", ".pypirc", ".netrc", ".git-credentials", ".pgpass",
		"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
		"authorized_keys", "known_hosts", "credentials":
		return true
	}

	switch filepath.Ext(lower) {
	case ".pem", ".key", ".crt", ".p12", ".pfx", ".der", ".jks", ".keystore":
		return true
	}
	return false
}

// sensitivePathRe 是整条路径的凭据判定，语义对齐
// provider/request/rules/reject.expr 的 read/edit 拒绝规则（含其中的目录分量
// .ssh / .aws/credentials / .kube/config）。
//
// 与 reject.expr 的两处差异都是有意收紧：
//   - .ssh 允许以路径结束（".ssh" 本身），因为 file 工具会直接拿目录名做
//     copy/move/link，而 reject.expr 只处理 read/edit 的文件 path；
//   - 多收 id_ecdsa / .pgpass / credentials，与上面的 IsSensitivePathName 保持一致。
var sensitivePathRe = regexp.MustCompile(
	`(?i)(^|[\\/])(\.env($|\.)|\.npmrc$|\.pypirc$|\.netrc$|\.pgpass$|\.git-credentials$|` +
		`\.aws[\\/]credentials$|\.kube[\\/]config$|\.ssh($|[\\/])|id_rsa$|id_dsa$|id_ecdsa$|` +
		`id_ed25519$|authorized_keys$|known_hosts$|credentials$)|` +
		`\.(pem|key|crt|p12|pfx|der|jks|keystore)$`)

// IsSensitivePath 判断整条相对/绝对路径是否指向凭据或密钥文件。
//
// 与 IsSensitivePathName 的区别：后者只看单个路径分量（目录遍历时逐层判断），
// 这里看整条路径，用于拿到完整路径却只有一个字符串的场景（例如 file 工具的
// src/dst 参数——它可能是 ".alkaid0/temp/x" 这类会绕过文件名判定的目标）。
func IsSensitivePath(p string) bool {
	if p == "" {
		return false
	}
	return sensitivePathRe.MatchString(p)
}
