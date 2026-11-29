// Package phrase 实现基于配置的短语系统：/s <short> 展开为长内容发送。
// 短语表读取自配置文件 Context 块下的 Phrase（config.Context.Phrase）。
package phrase

import (
	"fmt"
	"strings"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
)

// Enabled 短语系统是否启用（全局配置包装）。
func Enabled() bool {
	return config.GlobalConfig.Context.Phrase.Enable
}

// EnabledFor 返回指定工作区生效配置中短语系统是否启用。
func EnabledFor(root string) bool {
	return config.For(root).Context.Phrase.Enable
}

// All 返回配置的全部短语（仅在启用时，保持配置顺序）。
//
// 未启用、或短语表缺失/被写成 null 时返回空切片而不是 nil：本函数的结果会被
// 直接序列化（如 alk.cxykevin.top/phrases/list），nil 切片会变成 "phrases": null，
// 客户端拿到 null 后既无法遍历也无法在配置树里新增（null 不是数组）。
func All() []cfgStructs.Phrase {
	return AllFor("")
}

// AllFor 返回指定工作区生效配置的全部短语。
func AllFor(root string) []cfgStructs.Phrase {
	if !EnabledFor(root) {
		return []cfgStructs.Phrase{}
	}
	if phrases := config.For(root).Context.Phrase.Phrases; phrases != nil {
		return phrases
	}
	return []cfgStructs.Phrase{}
}

// Lookup 按短键查询短语（短键两侧空白被忽略）。
func Lookup(short string) (cfgStructs.Phrase, bool) {
	return LookupFor("", short)
}

// LookupFor 在指定工作区的生效配置中按短键查询短语。
func LookupFor(root, short string) (cfgStructs.Phrase, bool) {
	short = strings.TrimSpace(short)
	for _, p := range AllFor(root) {
		if p.Short == short {
			return p, true
		}
	}
	return cfgStructs.Phrase{}, false
}

// ListText 渲染短语列表文本（/s 无参数时的输出）。
func ListText() string {
	return ListTextFor("")
}

// ListTextFor 渲染指定工作区的短语列表文本。
func ListTextFor(root string) string {
	list := AllFor(root)
	if len(list) == 0 {
		return "**No phrases configured.** 在 `config.json` 的 `phrase.phrases` 中配置 `{short, text, desc}` 并将 `phrase.enable` 设为 `true`。"
	}
	var b strings.Builder
	b.WriteString("**Configured phrases:**\n")
	for _, p := range list {
		b.WriteString(fmt.Sprintf("  **`%s`**", p.Short))
		if p.Desc != "" {
			b.WriteString(fmt.Sprintf(" — %s", p.Desc))
		}
		b.WriteString(fmt.Sprintf(": %s\n", p.Text))
	}
	return b.String()
}
