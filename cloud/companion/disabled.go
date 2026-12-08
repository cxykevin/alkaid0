//go:build !enable_companion

package companion

import (
	"net/http"
	"sync"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/log"
	"github.com/cxykevin/alkaid0/notify"
)

var logger = log.New("cloud/companion")

var startOnce sync.Once

// Start 在未编入随行的构建里是空实现。
// 配置 Enable=true 时无法真正启动，只能通过进程级通知提示用户当前二进制
// 不含随行（需要 enable_companion 编译标签重新构建）。
func Start(_ http.Handler) {
	startOnce.Do(func() {
		cfg := config.GlobalConfigSafe().Cloud.Companion
		storeStatus(func(s *Status) {
			s.Compiled = false
			s.Enabled = cfg.Enable
		})
		if !cfg.Enable {
			return
		}
		logger.Warn("companion is enabled in config, but this binary was built without the enable_companion tag")
		report(msgNotCompiled, notify.StatusWarning,
			"Companion is not built into this binary",
			"Cloud.Companion is enabled in the config, but this binary was compiled without the enable_companion tag.",
			"go build -tags enable_companion .",
			map[string]string{"tag": "enable_companion"})
	})
}
