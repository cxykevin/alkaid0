package build

import (
	"errors"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/config/structs"
)

// GetModelConfig 获取全局配置中的模型配置。
func GetModelConfig(modelID int32) (*structs.ModelConfig, error) {
	return GetModelConfigFor(config.GlobalConfigSafe(), modelID)
}

// GetModelConfigFor 获取指定配置快照中的模型配置。
// 调用方应传入 config.For(session.Root) 得到的项目生效配置。
func GetModelConfigFor(cfg *structs.Config, modelID int32) (*structs.ModelConfig, error) {
	if cfg == nil {
		cfg = config.GlobalConfigSafe()
	}
	modelConfig, ok := cfg.Model.Models[modelID]
	if !ok {
		modelConfig, ok = cfg.Model.Models[cfg.Model.DefaultModelID]
		if !ok {
			return nil, errors.New("Model not found")
		}
	}
	return &modelConfig, nil
}
