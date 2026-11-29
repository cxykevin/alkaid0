//go:build !windows

package config

import (
	"fmt"
	"os"
)

// checkOverridePermission 在 Unix 语义下要求 override 文件严格 0600。
func checkOverridePermission(path string, info os.FileInfo) error {
	if info.Mode().Perm() != 0o600 {
		return fmt.Errorf("override file permission must be 0600, got %04o: %s", info.Mode().Perm(), path)
	}
	return nil
}
