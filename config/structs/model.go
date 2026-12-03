package structs

// ModelType 模型类型
type ModelType string

// 模型类型
const (
	ModelTypeLLM       ModelType = ""
	ModelTypeEmbedding ModelType = "embedding"
	ModelTypeRerank    ModelType = "rerank"
)

// ProviderSpecificConfig 特定模型提供方配置结构
type ProviderSpecificConfig struct {
	EnableDeepseekThinking    bool `default:"false"`
	EnableReasoningEffort     bool `default:"true"`
	EnableTopP                bool `default:"false"`
	EnableTemperature         bool `default:"false"`
	EnableTopK                bool `default:"false"`
	EnableUsage               bool `default:"true"`
	Dimension                 int  `default:"0"`     // Embedding 模型维度, 嵌入模型必填
	EnableToolCallingCompat   bool `default:"false"` // 历史回放兼容模式：把"一个 assistant 携带多个 tool_calls"的消息拆分为逐条"单 tool_call + 结果"，适配逐条转换 role:tool 消息的 OpenAI→Anthropic 代理（默认关闭）
	EnableTrailingUserMessage bool `default:"false"` // 收尾消息兼容模式：请求以 role:"tool"（tool_result）结果消息结尾时追加一条 user 收尾消息，适配拒绝以 tool_result 结尾请求的 OpenAI→Anthropic 转换代理（默认关闭）
	// EnablePromptCacheKey 请求级显式缓存路由键（prompt_cache_key = 会话/模型/子代理标识），
	// 供 OpenAI 系网关把同一会话路由到同一缓存分片，提高前缀缓存命中（默认关闭）。
	EnablePromptCacheKey bool `default:"false"`
	// EnablePromptCacheBreakpoints 显式缓存断点（Anthropic 系）：在稳定前缀（system + 最后一条
	// 历史回放消息）末尾插入 cache_control:{"type":"ephemeral"}，让网关自己打缓存标记
	// （默认关闭；仅对识别该字段的 Anthropic 兼容端点有效）。
	EnablePromptCacheBreakpoints bool `default:"false"`
	// EnablePhase 历史回放携带 phase 字段（GPT/Codex 系 API）：流式响应里的 phase 始终原样落库，
	// 开启后回放时原样回传给模型。该字段区分"过程叙述（commentary）"与"最终答复（final_answer）"，
	// 缺失会让模型看不出自己上一轮是否已收尾，容易干一半就停，明显掉性能（默认关闭，仅对下发
	// 该字段的供应商有意义）。
	EnablePhase bool `default:"false"`
	// EnableOpencodeSession OpenCode Go 第三方客户端标识：每个聊天请求携带
	// x-opencode-session 请求头（值 = 会话标识，同一会话稳定），供网关做路由与
	// 提示缓存优化（默认关闭；仅对 OpenCode Go 端点有意义）。
	EnableOpencodeSession bool `default:"false"`
}

// ModelConfig 单个模型配置结构
type ModelConfig struct {
	ModelName             string    `default:"Kimi K2 Thinking"`              // 模型名称
	ModelID               string    `default:"kimi-k2-thinking"`              // 模型ID
	ModelDescription      string    `default:""`                              // 模型描述
	ModelAddPrompt        string    `default:""`                              // 模型添加提示
	ModelTopP             float32   `default:"-1"`                            // 模型TopP，-1 代表默认
	ModelTopK             float32   `default:"-1"`                            // 模型TopK，-1 代表默认
	ModelTemperature      float32   `default:"-1"`                            // 模型温度，-1 代表默认
	TokenLimit            int32     `default:"8192"`                          // 模型上下文上限（输入+输出总预算），不是输出上限
	MaxCompletionTokens   int32     `default:"16384"`                         // 最大输出 token 数（请求的 max_completion_tokens），使用时会夹到 4096–32768
	ProviderURL           string    `default:"https://openrouter.com/api/v1"` // 覆写模型提供者URL
	ProviderKey           string    `default:"sk-or-xxx"`                     // 复写模型提供者Key
	EnableThinking        bool      `default:"false"`                         // 是否启用思考
	CompressSize          uint32    `default:"128000"`                        // 压缩大小
	Hide                  bool      `default:"false"`                         // 在列表中隐藏
	Type                  ModelType `default:""`                              // 模型类型
	CachePriceMultiplier  float32   `default:"0.2"`                           // 缓存命中 token 相对输入价格的倍率（仅按模型，用于 trace 保留/破坏缓存成本决策）
	CacheRetentionMinutes int32     `default:"180"`                           // 缓存保留时间（分钟），从会话最后活动时间起算，超过则强制清除 trace
	// VisionMaxImageDimension 图片注入上下文前的长边缩放上限（像素）。
	// 0 表示不缩放；图片按内容寻址存到工作区 .alkaid0/images，模型只收到缩放后的那一份。
	VisionMaxImageDimension int                    `default:"1568"`
	ProviderSpecificConfig  ProviderSpecificConfig // 特定模型提供方配置
}

// ModelsConfig 模型配置结构
type ModelsConfig struct {
	ProviderURL    string                `default:"https://openrouter.com/api/v1"` // 模型提供者URL
	ProviderKey    string                `default:"sk-or-xxx"`                     // 模型提供者Key
	DefaultModelID int32                 `default:"0"`
	Models         map[int32]ModelConfig `default:"{}"` // 模型列表, value为模型配置
}
