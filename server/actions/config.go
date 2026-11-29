package actions

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/cxykevin/alkaid0/config"
	cfgStructs "github.com/cxykevin/alkaid0/config/structs"
)

// ---- Request/Response types ----

// ConfigGetRequest 获取配置的请求。
//
// Project=true 时读取指定会话工作区的项目配置（全局配置 + override），
// 此时必须提供已绑定到当前连接的 SessionID。
type ConfigGetRequest struct {
	Project   bool   `json:"project,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

// ConfigGetResponse 获取配置的响应
//
// Config 是**在配置读锁内**序列化出的 JSON 快照，而不是指向全局配置对象的指针。
// 若直接返回 *cfgStructs.Config，jsonrpc 层会在 handler 返回之后、脱离任何锁的情况下
// 序列化它，同时遍历 Model.Models 等 map；此时并发的 config/set（reflect.SetMapIndex）
// 或 /reload（EnsureCacheDefaults 写 map）会让 Go 运行时
// fatal("concurrent map iteration and map write") 终止整个进程。
// 用 json.RawMessage 承载快照，线上报文格式完全不变（仍为 {"config":{...}}）。
type ConfigGetResponse struct {
	Config json.RawMessage `json:"config"`
	// Project 仅在 project=true 时返回：该工作区的 override 状态与原始内容。
	Project *ProjectConfigView `json:"project,omitempty"`
}

// ProjectConfigView 项目级配置视图。
type ProjectConfigView struct {
	Path     string          `json:"path"`
	Override json.RawMessage `json:"override"`
	Applied  bool            `json:"applied"`
	Error    string          `json:"error,omitempty"`
}

// ConfigSetRequest 设置配置的请求
// Config 字段接受部分配置，未指定的字段保持现有值不变
type ConfigSetRequest struct {
	Config json.RawMessage `json:"config"`
	// Project=true 时写入指定会话工作区的 .alkaid0/override.json；
	// 此时必须提供已绑定到当前连接的 SessionID。
	Project   bool   `json:"project,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
}

// ConfigSetResponse 设置配置的响应
// 显式返回非 nil 的空对象：成功响应为 `{"result":{}}`，与 ConfigGet 的
// ConfigGetResponse 对称。历史上 ConfigSet 曾返回 nil,nil，导致 jsonrpc 框架
// 对带 ID 的请求不发送响应、前端永久等待挂起（框架层现已兜底，见 server.go）。
type ConfigSetResponse struct{}

// ---- Handler functions ----

// ConfigGet 返回完整的当前配置（读锁内序列化的快照）。
//
// project=false（默认）：返回全局配置，行为与历史版本完全一致。
// project=true：返回指定会话工作区的生效配置（全局 + override），并附带原始
// override 内容与状态。
func ConfigGet(req ConfigGetRequest, _ func(string, any, *string) error, connID uint64) (ConfigGetResponse, error) {
	if !req.Project {
		snapshot, err := config.SnapshotJSON()
		if err != nil {
			return ConfigGetResponse{}, fmt.Errorf("failed to serialize config: %w", err)
		}
		return ConfigGetResponse{Config: snapshot}, nil
	}

	cwd, err := projectWorkspaceForConn(req.SessionID, connID)
	if err != nil {
		return ConfigGetResponse{}, err
	}
	effective := config.For(cwd)
	snapshot, err := json.Marshal(effective)
	if err != nil {
		return ConfigGetResponse{}, fmt.Errorf("failed to serialize project config: %w", err)
	}
	status := config.OverrideStatusFor(cwd)
	raw, found, overrideErr := config.ReadOverride(cwd)
	if !found || len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	view := &ProjectConfigView{
		Path:     config.OverridePath(cwd),
		Override: raw,
		Applied:  status.Applied,
		Error:    status.Error,
	}
	if overrideErr != nil {
		view.Error = overrideErr.Error()
	}
	return ConfigGetResponse{Config: snapshot, Project: view}, nil
}

// projectWorkspaceForConn 解析并鉴权 project=true 请求的目标工作区。
//
// 只接受当前连接通过 session/new 或 session/resume 绑定过的会话，避免任何
// 连接凭一个字符串读写其他会话所在的项目配置。
func projectWorkspaceForConn(sessionID string, connID uint64) (string, error) {
	if strings.TrimSpace(sessionID) == "" {
		return "", fmt.Errorf("sessionId is required when project=true")
	}
	cwd, chatID, err := resolveSessionTarget(sessionID)
	if err != nil {
		return "", fmt.Errorf("invalid sessionId: %v", err)
	}
	canonical := cwd2SessionID(cwd, chatID)
	if !sessionBoundToConn(connID, canonical) {
		return "", fmt.Errorf("session %s is not bound to this connection", canonical)
	}
	return cwd, nil
}

// ConfigSet 写入配置并自动重载
// 接受完整的或部分的配置 JSON，通过 json.Unmarshal 合并到现有配置中
// 只有请求中显式指定的字段会被更新，未指定的字段保持现有值
// 保存后自动触发所有注册的重载钩子（配置广播推送等）
func ConfigSet(req ConfigSetRequest, _ func(string, any, *string) error, connID uint64) (ConfigSetResponse, error) {
	if req.Config == nil {
		return ConfigSetResponse{}, fmt.Errorf("config is required")
	}

	// 校验为合法 JSON
	if !json.Valid(req.Config) {
		return ConfigSetResponse{}, fmt.Errorf("invalid JSON config")
	}

	// project=true：只写当前绑定会话工作区的 .alkaid0/override.json，
	// 不触碰全局配置，也不触发全局 reload hooks。
	if req.Project {
		cwd, err := projectWorkspaceForConn(req.SessionID, connID)
		if err != nil {
			return ConfigSetResponse{}, err
		}
		var patch map[string]any
		if err := json.Unmarshal(req.Config, &patch); err != nil || patch == nil {
			return ConfigSetResponse{}, fmt.Errorf("config patch must be a JSON object")
		}
		if err := config.ApplyOverridePatch(cwd, req.Config); err != nil {
			return ConfigSetResponse{}, fmt.Errorf("failed to write project override: %w", err)
		}
		return ConfigSetResponse{}, nil
	}

	// 合并到 GlobalConfig（真正的局部更新：仅 patch 中显式出现的字段被覆盖，
	// 其余保持现有值）。在写锁下完成合并，避免与并发读者（buildModelList、
	// 各 handler）形成数据竞争。
	//
	// 为什么不用 json.Unmarshal(req.Config, cfg)：encoding/json 对 struct 字段
	// （如 Server.Host）是就地更新、未出现的字段保持原值，但对 map 类型字段
	// （如 Model.Models 是 map[int32]ModelConfig）遇到 patch 中出现的键会用全新
	// 解码的值整体替换，丢失该键下未在 patch 中的字段——表现为"改一个模型字段，
	// 该模型其余字段被清零/重置"。因此改为 applyPatch 做逐字段深度合并。
	//
	// previous 是提交前的已发布配置（写时复制：发布后不会再被修改），
	// 用于落盘失败时回滚，保证 config/set"要么整体成功、要么整体回滚"。
	previous := config.GlobalConfigSafe()
	cfg, commit, discard := config.GlobalConfigForWrite()
	var patch map[string]any
	if err := json.Unmarshal(req.Config, &patch); err != nil {
		discard()
		return ConfigSetResponse{}, fmt.Errorf("failed to apply config: %v", err)
	}
	applyErr := applyPatch(reflect.ValueOf(cfg), patch)
	if applyErr == nil {
		// 补充真正的删除语义：Go 的 encoding/json 对 map 值传 null 只会把该键
		// 置零而不删除。applyPatch 已在 map 字段中直接删除 null 键，这里再
		// 跑一遍 applyNullDeletes 作为防御，覆盖可能的边界情形。
		applyNullDeletes(cfg, req.Config)
		// 副本可能来自尚未归一化的旧配置（历史落盘的 null → nil map / slice），
		// 保存前统一归一化为 {} / []，避免 null 在 config/get 与落盘文件里一直沿用。
		config.EnsureContainerDefaults(cfg)
		// Context.Codebase 的三个调参为 0 时补初始值（0 在运行时一律被当成默认值），
		// 避免客户端写回零值后 config/get 与磁盘文件长期显示 0。
		config.EnsureCodebaseDefaults(cfg)
	}
	if applyErr != nil {
		// 补丁应用失败：丢弃副本。写时复制让"失败的 config/set 把半成品补丁
		// 留在运行中的配置里"这件事不再可能发生。
		discard()
		return ConfigSetResponse{}, fmt.Errorf("failed to apply config: %v", applyErr)
	}
	// 提交（整体替换指针发布新配置）
	commit()

	// 保存到文件并触发重载钩子。落盘失败必须上报：否则内存里已经是新配置、
	// 磁盘上还是旧的，重启后用户的修改凭空消失，而本次调用却报告成功。
	if err := config.Save(); err != nil {
		// 上报失败的同时必须回滚已发布的内存配置：否则本次调用报告失败，
		// 但 config/get 已经能看到部分补丁生效，用户以为"什么都没改"。
		// 仅当当前指针仍是本次提交的克隆时才回滚，绝不覆盖并发写入者的新配置。
		if config.GlobalConfigSafe() == cfg && previous != nil {
			config.GlobalConfigSwap(*previous)
		}
		return ConfigSetResponse{}, fmt.Errorf("failed to save config: %w", err)
	}

	return ConfigSetResponse{}, nil
}

// applyPatch 把部分更新 patch（通用 map）递归合并进 dst，实现真正的局部更新。
//
// encoding/json 对 map 类型字段（如 Model.Models 是 map[int32]ModelConfig）的
// 合并是"整体替换"：patch 中出现某个键时，用全新解码的值覆盖该键，该键下未在
// patch 中出现的字段全部归零。因此对 patch 值仍为对象（JSON 对象反序列化后是
// map[string]any）的键做递归合并；map 字段的键先取目标中已存在的值作为基底再
// 合并，未指定的子字段保持原值。标量/数组整体赋值，类型不匹配时返回错误
// （与原 json.Unmarshal 一样导致"保存失败"）。
func applyPatch(dst reflect.Value, patch map[string]any) error {
	for dst.Kind() == reflect.Pointer || dst.Kind() == reflect.Interface {
		if dst.IsNil() {
			return nil // nil 指针无可写目标
		}
		dst = dst.Elem()
	}
	switch dst.Kind() {
	case reflect.Struct:
		t := dst.Type()
		for i := 0; i < t.NumField(); i++ {
			field := t.Field(i)
			if field.PkgPath != "" {
				continue // 未导出字段
			}
			name, ok := jsonName(field)
			if !ok {
				continue
			}
			v, present := jsonPatchValue(patch, name)
			if !present {
				continue
			}
			if child, ok := v.(map[string]any); ok {
				if err := applyPatch(dst.Field(i), child); err != nil {
					return err
				}
			} else if v == nil {
				// null 对 struct 字段：保持原值（与 encoding/json 语义一致）。
				continue
			} else if err := setJSONValue(dst.Field(i), v); err != nil {
				return err
			}
		}
	case reflect.Map:
		if dst.IsNil() {
			dst.Set(reflect.MakeMap(dst.Type()))
		}
		for key, v := range patch {
			mapKey, ok := parseMapKey(dst.Type().Key(), key)
			if !ok {
				continue
			}
			if v == nil {
				dst.SetMapIndex(mapKey, reflect.Value{}) // 真正删除键
				continue
			}
			// 以已存在值为基底，避免整体替换丢失未 patch 字段。
			elem := reflect.New(dst.Type().Elem()).Elem()
			if existing := dst.MapIndex(mapKey); existing.IsValid() {
				elem.Set(existing)
			}
			if child, ok := v.(map[string]any); ok {
				if err := applyPatch(elem, child); err != nil {
					return err
				}
			} else if err := setJSONValue(elem, v); err != nil {
				return err
			}
			dst.SetMapIndex(mapKey, elem)
		}
	default:
		if err := setJSONValue(dst, patch); err != nil {
			return err
		}
	}
	return nil
}

// setJSONValue 把 JSON 值 v 整体赋值到目标字段（标量/数组/嵌套结构），
// 通过 json.Marshal + json.Unmarshal 完成类型安全的解码与校验（类型不匹配
// 返回错误）。目标为指针时先分配实例。
func setJSONValue(dst reflect.Value, v any) error {
	for dst.Kind() == reflect.Pointer || dst.Kind() == reflect.Interface {
		if dst.IsNil() {
			if !dst.CanSet() {
				return nil
			}
			dst.Set(reflect.New(dst.Type().Elem()))
			dst = dst.Elem()
			continue
		}
		dst = dst.Elem()
	}
	if v == nil {
		dst.Set(reflect.Zero(dst.Type()))
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst.Addr().Interface())
}

// applyNullDeletes 删除配置中 patch 标记为 null 的 map 键。
//
// Go 的 encoding/json 对 map 值传 null 并不会删除该键，而是把值置零
// （例如 map[int32]ModelConfig 解码 {"1":null} 后键 1 仍在，只是内容清空）。
// config/set 依赖 unmarshal 合并语义，因此需要本函数补充真正的删除：
// 遍历 patch（通用 map），凡值为 null 的键，在对应配置 map 中删除该键。
// 只对 map 类型的配置字段生效；struct 字段传 null 保持 unmarshal 的置零行为。
func applyNullDeletes(cfg *cfgStructs.Config, raw json.RawMessage) {
	var patch map[string]any
	if err := json.Unmarshal(raw, &patch); err != nil {
		return
	}
	deleteNullMapKeys(reflect.ValueOf(cfg), patch)
}

// deleteNullMapKeys 递归遍历 patch，删除 dst 中对应 map 字段里值为 null 的键。
func deleteNullMapKeys(dst reflect.Value, patch map[string]any) {
	for dst.Kind() == reflect.Pointer || dst.Kind() == reflect.Interface {
		if dst.IsNil() {
			return
		}
		dst = dst.Elem()
	}
	switch dst.Kind() {
	case reflect.Struct:
		t := dst.Type()
		for i := 0; i < t.NumField(); i++ {
			name, ok := jsonName(t.Field(i))
			if !ok {
				continue
			}
			v, present := patch[name]
			if !present {
				continue
			}
			if child, ok := v.(map[string]any); ok {
				deleteNullMapKeys(dst.Field(i), child)
			}
		}
	case reflect.Map:
		if dst.IsNil() {
			return
		}
		for key, v := range patch {
			if v != nil {
				continue
			}
			mapKey, ok := parseMapKey(dst.Type().Key(), key)
			if !ok {
				continue
			}
			dst.SetMapIndex(mapKey, reflect.Value{})
		}
	}
}

// jsonPatchValue 在 patch 中查找字段 name 对应的值：优先精确匹配（json tag 或
// 字段名本身），否则大小写不敏感匹配——与 encoding/json 对无 tag 字段名的
// 匹配语义一致（如 patch 键 "defaultModelID" 对应字段 DefaultModelID）。
func jsonPatchValue(patch map[string]any, name string) (any, bool) {
	if v, ok := patch[name]; ok {
		return v, true
	}
	for k, v := range patch {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return nil, false
}

// jsonName 返回 struct 字段在 JSON 中的键名。无 json tag 时与 encoding/json
// 一致，使用字段名本身；`json:"-"` 返回 false。
func jsonName(f reflect.StructField) (string, bool) {
	tag := f.Tag.Get("json")
	if tag == "" {
		return f.Name, true
	}
	name, _, _ := strings.Cut(tag, ",")
	if name == "-" {
		return "", false
	}
	if name == "" {
		return f.Name, true
	}
	return name, true
}

// parseMapKey 把 patch 中的字符串键解析成 map 的实际键类型
// （如 "1" → map[int32] 的键 1），失败返回 false。
// 与 encoding/json 的 map 键解码一致：JSON 对象键总是字符串，
// 数字/布尔类型从字符串直接解析。
func parseMapKey(t reflect.Type, key string) (reflect.Value, bool) {
	k := reflect.New(t).Elem()
	switch t.Kind() {
	case reflect.String:
		k.SetString(key)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, err := strconv.ParseInt(key, 10, t.Bits())
		if err != nil {
			return reflect.Value{}, false
		}
		k.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(key, 10, t.Bits())
		if err != nil {
			return reflect.Value{}, false
		}
		k.SetUint(n)
	case reflect.Bool:
		b, err := strconv.ParseBool(key)
		if err != nil {
			return reflect.Value{}, false
		}
		k.SetBool(b)
	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(key, t.Bits())
		if err != nil {
			return reflect.Value{}, false
		}
		k.SetFloat(f)
	default:
		if err := json.Unmarshal([]byte(strconv.Quote(key)), k.Addr().Interface()); err != nil {
			return reflect.Value{}, false
		}
	}
	return k, true
}
