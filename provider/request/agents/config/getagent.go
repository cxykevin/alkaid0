package agentconfig

import (
	_ "embed" // embed
	"encoding/json"
	"maps"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/config/structs"
	"github.com/cxykevin/alkaid0/log"
)

//go:embed builtins.json
var builtinsJSONString string

var builtins map[string]structs.AgentConfig

var logger = log.New("agents/builtins")

func init() {
	err := json.Unmarshal([]byte(builtinsJSONString), &builtins)
	if err != nil {
		logger.Error("load builtin agents failed: %v", err)
	}
}

// GetAgentConfig 获取全局 agent 配置。
func GetAgentConfig(agentID string) (structs.AgentConfig, bool) {
	return GetAgentConfigFor(config.GlobalConfigSafe(), agentID)
}

// GetAgentConfigFor 获取指定配置快照中的 agent 配置。
func GetAgentConfigFor(cfg *structs.Config, agentID string) (structs.AgentConfig, bool) {
	if cfg == nil {
		cfg = config.GlobalConfigSafe()
	}
	val, ok := cfg.Agent.Agents[agentID]
	if !ok {
		val, ok = builtins[agentID]
		return val, ok
	}
	return val, ok
}

// GetAgentConfigMap 获取全局 agent 配置表。
func GetAgentConfigMap() map[string]structs.AgentConfig {
	return GetAgentConfigMapFor(config.GlobalConfigSafe())
}

// GetAgentConfigMapFor 获取指定配置快照中的 agent 配置表。
func GetAgentConfigMapFor(cfg *structs.Config) map[string]structs.AgentConfig {
	if cfg == nil {
		cfg = config.GlobalConfigSafe()
	}
	if cfg.Agent.IgnoreBuiltinAgents {
		return cfg.Agent.Agents
	}
	return mergeMap(cfg.Agent.Agents, builtins)
}

func mergeMap(a, b map[string]structs.AgentConfig) map[string]structs.AgentConfig {
	result := make(map[string]structs.AgentConfig)
	maps.Copy(result, a)
	maps.Copy(result, b)
	return result
}
