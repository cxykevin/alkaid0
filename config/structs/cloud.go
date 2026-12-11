package structs

// CloudConfig 云 / 随行相关配置
type CloudConfig struct {
	Companion CompanionConfig // 随行：内嵌 tailnet 节点，把 ACP 服务暴露到 tailnet
}

// CompanionConfig 随行（companion）配置。
//
// 随行会在进程内嵌一个 tailnet 节点（github.com/cxykevin/tslite），把现有的
// ACP HTTP 服务（/、/info、/gc、/debug/pprof 与 Server.Path）在应用内 7 层
// 直接监听 tailnet 的 Server.Port 端口，客户端可在任意网络下直连。
//
// 该功能默认关闭，且必须使用 enable_companion 编译标签才会编入二进制；
// 未编入时即使 Enable 为 true 也只会通过进程级通知提示，节点不会启动。
type CompanionConfig struct {
	// Enable 是否启用随行。还需要二进制带 enable_companion 编译标签。
	Enable bool `default:"false"`
	// Hostname 节点主机名；为空时使用 alk-<本机主机名>。
	// 客户端按 alk- 前缀探测随行节点。
	Hostname string `default:""`
	// AuthKey tailnet 认证密钥；为空时走交互登录（登录链接写入 ts_url.txt）。
	AuthKey string `default:""`
	// ControlURL 控制平面地址（如自建 Headscale）；为空时使用 Tailscale 官方控制平面。
	ControlURL string `default:""`
	// TrustedDomains 控制平面域名白名单；非空时整体替换默认的
	// tailscale.com / tailscale.io（用于自建控制平面）。
	TrustedDomains []string `default:""`
	// LoginURL 额外信任的登录主机（Headscale 风格的登录跳转白名单），
	// 不改变 ControlURL。
	LoginURL string `default:""`
	// StateDir 节点状态目录；为空时使用 <配置目录>/companion。
	StateDir string `default:""`
}
