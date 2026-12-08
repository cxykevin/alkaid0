package structs

// Config 主配置结构
type Config struct {
	JSONSchema string `json:"$schema" default:"https://raw.githubusercontent.com/cxykevin/alkaid0/refs/heads/main/docs/schemas/config.json"`
	Version    int32
	Model      ModelsConfig
	Agent      AgentsConfig
	ThemeID    int32
	Server     RPCConfig
	// IgnoreSignals 为 true 时忽略 SIGTERM/SIGINT/SIGQUIT 信号，进程不会因这些信号退出
	IgnoreSignals bool `json:"ignoreSignals" default:"false"`
	Context       ContextConfig
	// DataMask 敏感数据出站脱敏配置
	DataMask DataMaskConfig
	// Feedback 反馈上报配置
	Feedback FeedbackConfig
	// Python 全局 IPython 虚拟环境配置
	Python PythonConfig
	// Hooks 事件钩子：在会话的关键时刻执行外部命令（阻塞等待命令退出）
	Hooks HooksConfig
	// Cloud 云 / 随行配置（进程级能力，不支持项目级覆盖）
	Cloud CloudConfig
}
