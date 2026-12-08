package actions

import (
	"github.com/cxykevin/alkaid0/cloud/companion"
)

// CompanionStatusRequest 随行状态请求（无参数）。
type CompanionStatusRequest struct{}

// CompanionStatus 返回随行的运行时快照。
//
// 纯请求-响应，不要求连接声明能力；未声明能力的客户端也可以主动轮询。
// 返回：是否编入（compiled）/ 是否启用（enabled）/ 是否在监听（running）/
// 节点名 / tailnet 域名与地址 / 客户端可直接使用的完整地址（含 key）/
// 需要交互登录时的登录链接 / 最近一次错误。
func CompanionStatus(_ CompanionStatusRequest, _ func(string, any, *string) error, _ uint64) (companion.Status, error) {
	return companion.Snapshot(), nil
}
