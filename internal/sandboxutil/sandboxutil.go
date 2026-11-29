// Package sandboxutil 把命令执行模块的属主 API 与 alkaid0 的运行用户配置接起来。
package sandboxutil

import (
	"os"

	"github.com/cxykevin/alkaid0-command-runner/sandbox"
	"github.com/cxykevin/alkaid0/config"
)

func owner() (string, string) {
	cfg := config.GlobalConfigSafe()
	return cfg.Agent.User, cfg.Agent.UserGroup
}

// MkdirAll 等价 os.MkdirAll，并把本次新建目录的属主设置为配置的运行用户。
func MkdirAll(path string, perm os.FileMode) error {
	user, group := owner()
	return sandbox.MkdirAllOwned(path, perm, user, group)
}

// ApplyFileOwner 把 path 的属主设置为配置的运行用户。
func ApplyFileOwner(path string) {
	user, group := owner()
	sandbox.ApplyFileOwner(path, user, group)
}
