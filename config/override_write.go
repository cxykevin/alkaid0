package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// ReadOverride 读取工作区的 override 文件原始内容。
//
// 文件不存在时返回 `{}` 与 found=false。文件存在但权限/格式不合法时返回错误。
func ReadOverride(workspace string) (json.RawMessage, bool, error) {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return nil, false, fmt.Errorf("invalid workspace: %w", err)
	}
	abs = filepath.Clean(abs)
	path := OverridePath(abs)
	data, err := readOverrideFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return json.RawMessage("{}"), false, nil
		}
		return nil, false, err
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, true, fmt.Errorf("invalid override JSON: %w", err)
	}
	if obj == nil {
		return json.RawMessage("{}"), true, nil
	}
	return json.RawMessage(data), true, nil
}

// ApplyOverridePatch 把 patch 合并进工作区 override 文件并原子写回。
//
// 这是“编辑 override 文件自身”的语义：对象递归合并、map 同名 key 合并、
// null 删除 map key、数组整段替换。写回后强制 0600 并失效该工作区缓存。
func ApplyOverridePatch(workspace string, patch json.RawMessage) error {
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return fmt.Errorf("invalid workspace: %w", err)
	}
	abs = filepath.Clean(abs)
	path := OverridePath(abs)

	var patchObj map[string]any
	if err := json.Unmarshal(patch, &patchObj); err != nil {
		return fmt.Errorf("invalid config patch JSON: %w", err)
	}
	if patchObj == nil {
		return fmt.Errorf("config patch must be a JSON object")
	}

	current := map[string]any{}
	data, err := readOverrideFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		if err := json.Unmarshal(data, &current); err != nil {
			return fmt.Errorf("existing override is invalid JSON: %w", err)
		}
		if current == nil {
			current = map[string]any{}
		}
	}

	mergeOverridePatch(current, patchObj)

	out, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal override: %w", err)
	}
	if err := atomicWriteOverride(path, out); err != nil {
		return err
	}
	InvalidateWorkspace(abs)
	return nil
}

// mergeOverridePatch 把 patch 合并进 override 文件对象本身。
// 与 base+override 的合并不同：这里的数组是整段替换。
func mergeOverridePatch(dst, patch map[string]any) {
	for key, v := range patch {
		if v == nil {
			delete(dst, key)
			continue
		}
		if child, ok := v.(map[string]any); ok {
			existing, _ := dst[key].(map[string]any)
			if existing == nil {
				existing = map[string]any{}
			}
			mergeOverridePatch(existing, child)
			dst[key] = existing
			continue
		}
		dst[key] = v
	}
}

func atomicWriteOverride(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create override directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".override.json.tmp-*")
	if err != nil {
		return fmt.Errorf("create override temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod override temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write override temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync override temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close override temp file: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("chmod override file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace override file: %w", err)
	}
	return nil
}
