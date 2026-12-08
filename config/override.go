package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cxykevin/alkaid0/config/structs"
)

// 项目级配置覆盖（project config override）。
//
// 每个工作区可以在 <workspace>/.alkaid0/override.json 放置一份覆盖配置。
// For(workspace) 返回「全局配置 + 该工作区 override」的生效配置；不同工作区
// 互不影响。覆盖文件不参与 Save()，全局 config.json 永远不会被项目值污染。
//
// 合并语义：
//   - 对象 / struct：递归合并，只覆盖写出的字段
//   - map：同名 key 递归合并，叶子覆盖；值为 null 时删除该 key
//   - slice：追加（全局元素在前，override 元素在后）
//   - 标量：覆盖
//   - null：仅对 map key 表示删除；struct 字段的 null 忽略
//
// 权限：文件必须是普通文件（拒绝符号链接），Unix 上必须严格 0600；
// 不满足时忽略 override 并记录状态，服务继续使用全局配置。
const (
	overrideDataDir  = ".alkaid0"
	overrideFileName = "override.json"
	// maxOverrideSize 限制覆盖文件大小，避免异常文件拖垮进程。
	maxOverrideSize = 1 << 20
)

// nonOverridableTopLevel 列出不允许被项目级 override 覆盖的顶层配置键。
//
// 这些是"进程级能力"：网络暴露面（Cloud.Companion 会把本机 ACP 发布到 tailnet）、
// 监听地址与密钥等。工作区来自任意仓库，一旦允许覆盖，克隆一个仓库就可能改变
// 本机的网络行为。
var nonOverridableTopLevel = []string{"Cloud"}

// OverrideStatus 描述某个工作区 override 文件的应用状态。
type OverrideStatus struct {
	Path    string
	Applied bool
	Error   string
}

type overrideSignature struct {
	exists bool
	// mod / size / mode 是廉价的快速判据；sum 是文件内容指纹。
	// 只靠 mtime 不够：部分文件系统的时间戳粒度很粗（Windows 的文件时间来自系统时钟，
	// 默认时钟中断约 15.6ms；FAT 与部分网络挂载可达 2s），同尺寸改写可能得到完全相同的
	// mtime+size，缓存就再也看不到新内容。覆盖文件有 1 MiB 上限，直接对内容取指纹。
	mod    int64
	size   int64
	mode   os.FileMode
	sum    uint64
	hashed bool
}

type overrideCacheEntry struct {
	generation uint64
	signature  overrideSignature
	config     *structs.Config
	status     OverrideStatus
}

var (
	// configGeneration 每次发布新的全局配置时自增，工作区缓存据此失效。
	configGeneration atomic.Uint64

	overrideCacheMu sync.RWMutex
	overrideCache   = map[string]overrideCacheEntry{}

	// lastOverrideStatus 记录最近一次构建各工作区时的状态（按绝对路径）。
	lastOverrideStatusMu sync.RWMutex
	lastOverrideStatus   = map[string]OverrideStatus{}
)

// For 返回指定工作区的生效配置。
//
// workspace 为空时返回进程全局配置。返回对象是只读快照（写时复制语义），
// 调用方不得修改；override 文件变化或全局配置重载后，下一次调用会返回新对象。
func For(workspace string) *structs.Config {
	if strings.TrimSpace(workspace) == "" {
		return GlobalConfigSafe()
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return GlobalConfigSafe()
	}
	abs = filepath.Clean(abs)

	globalConfigMu.RLock()
	base := GlobalConfig
	generation := configGeneration.Load()
	globalConfigMu.RUnlock()

	path := OverridePath(abs)
	sig := overrideFileSignature(path)

	overrideCacheMu.RLock()
	entry, ok := overrideCache[abs]
	overrideCacheMu.RUnlock()
	if ok && entry.generation == generation && entry.signature == sig {
		return entry.config
	}

	cfg, status := buildWorkspaceConfig(base, path, sig)
	// 如果构建期间全局配置又变了，不要把旧 base 的结果写入缓存。
	if configGeneration.Load() != generation {
		return cfg
	}
	overrideCacheMu.Lock()
	overrideCache[abs] = overrideCacheEntry{
		generation: generation,
		signature:  sig,
		config:     cfg,
		status:     status,
	}
	overrideCacheMu.Unlock()

	lastOverrideStatusMu.Lock()
	lastOverrideStatus[abs] = status
	lastOverrideStatusMu.Unlock()
	return cfg
}

// OverridePath 返回工作区 override 文件的绝对路径。
func OverridePath(workspace string) string {
	return filepath.Join(workspace, overrideDataDir, overrideFileName)
}

// InvalidateWorkspace 丢弃某个工作区的缓存，下一次 For 会重新读文件。
func InvalidateWorkspace(workspace string) {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return
	}
	abs = filepath.Clean(abs)
	overrideCacheMu.Lock()
	delete(overrideCache, abs)
	overrideCacheMu.Unlock()
	lastOverrideStatusMu.Lock()
	delete(lastOverrideStatus, abs)
	lastOverrideStatusMu.Unlock()
}

// OverrideStatusFor 返回最近一次构建该工作区配置时的 override 状态。
func OverrideStatusFor(workspace string) OverrideStatus {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return OverrideStatus{Error: fmt.Sprintf("invalid workspace: %v", err)}
	}
	abs = filepath.Clean(abs)
	lastOverrideStatusMu.RLock()
	status := lastOverrideStatus[abs]
	lastOverrideStatusMu.RUnlock()
	if status.Path == "" {
		status.Path = OverridePath(abs)
	}
	return status
}

// InvalidateAllWorkspaces 清空所有工作区缓存（全局配置发布后由内部调用）。
func invalidateAllWorkspaces() {
	overrideCacheMu.Lock()
	overrideCache = map[string]overrideCacheEntry{}
	overrideCacheMu.Unlock()
}

func bumpConfigGeneration() {
	configGeneration.Add(1)
}

func overrideFileSignature(path string) overrideSignature {
	info, err := os.Lstat(path)
	if err != nil {
		return overrideSignature{}
	}
	sig := overrideSignature{
		exists: true,
		mod:    info.ModTime().UnixNano(),
		size:   info.Size(),
		mode:   info.Mode(),
	}
	// 内容指纹：只在「普通文件 + 体积在上限内」时计算。读不到（权限、符号链接）时保持
	// hashed=false，此时仍退回 mtime+size 判据，真正的错误由 buildWorkspaceConfig 报告。
	if info.Mode().IsRegular() && info.Size() <= maxOverrideSize {
		if data, err := os.ReadFile(path); err == nil {
			sig.sum = overrideContentSum(data)
			sig.hashed = true
		}
	}
	return sig
}

// overrideContentSum 计算覆盖文件内容指纹（FNV-1a，无分配）。
//
// 覆盖文件很小（上限 1 MiB），取指纹比只靠 mtime+size 可靠：粗粒度时间戳的文件系统上
// 同尺寸改写会得到完全相同的签名。每次 For() 多读一个小文件，代价可忽略。
func overrideContentSum(data []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	sum := uint64(offset64)
	for _, b := range data {
		sum ^= uint64(b)
		sum *= prime64
	}
	return sum
}

func buildWorkspaceConfig(base *structs.Config, path string, sig overrideSignature) (*structs.Config, OverrideStatus) {
	status := OverrideStatus{Path: path}
	if !sig.exists {
		return base, status
	}
	data, err := readOverrideFile(path)
	if err != nil {
		status.Error = err.Error()
		return base, status
	}
	var over map[string]any
	if err := json.Unmarshal(data, &over); err != nil {
		status.Error = fmt.Sprintf("invalid override JSON: %v", err)
		return base, status
	}
	if over == nil {
		// 顶层 null：按空对象处理。
		over = map[string]any{}
	}
	// 进程级能力不允许被工作区覆盖：随行会把本机 ACP 暴露到 tailnet，
	// 若能由任意工作区的 override.json 打开，等于任意仓库都能改本机的网络暴露面。
	for _, k := range nonOverridableTopLevel {
		delete(over, k)
	}
	clone, err := cloneConfig(base)
	if err != nil {
		status.Error = fmt.Sprintf("clone config: %v", err)
		return base, status
	}
	if err := mergeOverride(reflect.ValueOf(clone).Elem(), over); err != nil {
		status.Error = fmt.Sprintf("apply override: %v", err)
		return base, status
	}
	EnsureContainerDefaults(clone)
	EnsureCodebaseDefaults(clone)
	status.Applied = true
	return clone, status
}

func readOverrideFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("override file must not be a symbolic link: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("override file must be a regular file: %s", path)
	}
	if err := checkOverridePermission(path, info); err != nil {
		return nil, err
	}
	if info.Size() > maxOverrideSize {
		return nil, fmt.Errorf("override file too large (%d bytes, max %d): %s", info.Size(), maxOverrideSize, path)
	}
	return os.ReadFile(path)
}

// mergeOverride 把 over 合并进 dst（dst 必须是 base 配置的深拷贝）。
func mergeOverride(dst reflect.Value, over any) error {
	for dst.Kind() == reflect.Pointer || dst.Kind() == reflect.Interface {
		if dst.IsNil() {
			if !dst.CanSet() {
				return nil
			}
			dst.Set(reflect.New(dst.Type().Elem()))
		}
		dst = dst.Elem()
	}
	switch dst.Kind() {
	case reflect.Struct:
		patch, ok := over.(map[string]any)
		if !ok {
			return setOverrideValue(dst, over)
		}
		t := dst.Type()
		for i := 0; i < t.NumField(); i++ {
			name, ok := elementJSONName(t.Field(i))
			if !ok {
				continue
			}
			v, present := elementPatchLookup(patch, name)
			if !present || v == nil {
				continue
			}
			if err := mergeOverride(dst.Field(i), v); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	case reflect.Map:
		patch, ok := over.(map[string]any)
		if !ok {
			return setOverrideValue(dst, over)
		}
		if dst.IsNil() {
			dst.Set(reflect.MakeMap(dst.Type()))
		}
		for key, v := range patch {
			mapKey, ok := parseElementMapKey(dst.Type().Key(), key)
			if !ok {
				return fmt.Errorf("invalid map key %q for %s", key, dst.Type())
			}
			if v == nil {
				dst.SetMapIndex(mapKey, reflect.Value{})
				continue
			}
			elem := reflect.New(dst.Type().Elem()).Elem()
			if existing := dst.MapIndex(mapKey); existing.IsValid() {
				elem.Set(existing)
			} else {
				elem = defaultOverrideElem(dst.Type().Elem())
			}
			if err := mergeOverride(elem, v); err != nil {
				return fmt.Errorf("map key %q: %w", key, err)
			}
			dst.SetMapIndex(mapKey, elem)
		}
	case reflect.Slice:
		items, ok := over.([]any)
		if !ok {
			return setOverrideValue(dst, over)
		}
		// 复制到新的底层数组，避免与已发布配置共享。
		out := reflect.MakeSlice(dst.Type(), dst.Len(), dst.Len()+len(items))
		reflect.Copy(out, dst)
		for _, item := range items {
			if item == nil {
				continue
			}
			elem := defaultOverrideElem(dst.Type().Elem())
			if err := mergeOverride(elem, item); err != nil {
				return err
			}
			out = reflect.Append(out, elem)
		}
		dst.Set(out)
	default:
		return setOverrideValue(dst, over)
	}
	return nil
}

func defaultOverrideElem(t reflect.Type) reflect.Value {
	v := reflect.New(t).Elem()
	switch t.Kind() {
	case reflect.Struct:
		defaulted := reflect.ValueOf(structs.BuildDefault(reflect.New(t).Interface()))
		for defaulted.Kind() == reflect.Interface || defaulted.Kind() == reflect.Pointer {
			defaulted = defaulted.Elem()
		}
		v.Set(defaulted)
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(t, 0, 0))
	}
	return v
}

func setOverrideValue(dst reflect.Value, v any) error {
	if !dst.CanSet() {
		return nil
	}
	if v == nil {
		// struct 字段的 null 视为忽略（不重置为默认值）。
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst.Addr().Interface())
}
