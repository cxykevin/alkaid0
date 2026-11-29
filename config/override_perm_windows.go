//go:build windows

package config

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// checkOverridePermission 在 Windows 上通过 DACL 校验：
// 只有当前用户 / SYSTEM / Administrators 可以写入 override 文件。
//
// Windows 的 os.FileMode.Perm() 恒为 0666（只读文件为 0444），无法表达
// Unix 的 0600，因此这里直接检查访问控制列表。
func checkOverridePermission(path string, _ os.FileInfo) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read override ACL failed: %w", err)
	}
	if sd == nil {
		return fmt.Errorf("override file has no security descriptor: %s", path)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return fmt.Errorf("read override DACL failed: %w", err)
	}
	if dacl == nil {
		return fmt.Errorf("override file has no DACL (everyone may have access): %s", path)
	}

	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return fmt.Errorf("resolve current user SID failed: %w", err)
	}
	allowed := []*windows.SID{user.User.Sid}
	if sid, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid); err == nil {
		allowed = append(allowed, sid)
	}
	if sid, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid); err == nil {
		allowed = append(allowed, sid)
	}

	writeMask := windows.ACCESS_MASK(windows.FILE_WRITE_DATA |
		windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_ATTRIBUTES |
		windows.FILE_WRITE_EA |
		windows.DELETE |
		windows.WRITE_DAC |
		windows.WRITE_OWNER |
		windows.GENERIC_WRITE)

	for i := 0; i < int(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return fmt.Errorf("read override ACE #%d failed: %w", i, err)
		}
		if ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		if ace.Mask&writeMask == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		ok := false
		for _, a := range allowed {
			if sid.Equals(a) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Errorf("override file ACL grants write access to a principal other than the current user/SYSTEM/Administrators: %s", path)
		}
	}
	return nil
}
