package u

import (
	"fmt"
	"path/filepath"
	"strings"
)

// EnsureWorkspacePath 校验 target 位于 root 之内，且路径中不出现被保护的分量
// （典型为 ".alkaid0"，会话数据库所在目录）。
//
// 为什么需要它：各工具（read/edit/search）此前的路径校验都是**纯词法**的
// （拒绝 ".."、绝对路径、通配符），这挡不住工作区内的一个符号链接——
// os.ReadFile / os.WriteFile / os.Stat 都会跟随链接，于是"相对路径"可以
// 读写工作区之外的文件。本函数做两件事：
//
//  1. 词法分量检查（不依赖文件是否存在，含新建文件的场景）；
//  2. 沿 target 向上取最长的**已存在**前缀做 filepath.EvalSymlinks 解析，
//     确认解析结果仍落在 root 之内，并对解析后的相对路径再查一次被保护分量
//     （防止 root 内的链接指向 .alkaid0 之类的受保护目录）。
//
// 返回 nil 表示安全；否则返回描述性错误。
func EnsureWorkspacePath(root, target string, deniedComponents ...string) error {
	return ensureWorkspacePath(root, target, false, deniedComponents...)
}

// EnsureWorkspacePathAllowingScratch 等同 EnsureWorkspacePath(root, target, Alkaid0DirName)，
// 但放行 <root>/.alkaid0/<临时目录>（见 Alkaid0ScratchDirs）。
//
// read / edit / file 用它：.alkaid0 整体受保护（会话库、记忆、已启用技能、图片库、
// 项目 override 都在里面），但 temp 在沙盒策略里是登记为可读写的临时目录
// （terminal/sandbox/policy.go 的 addWorkspaceAlkaid0）。工具层若连它一起拒绝，
// AI 在 run 里写得进自己的中间产物、却无法用 read/edit 取回或续写，形成死角。
func EnsureWorkspacePathAllowingScratch(root, target string) error {
	return ensureWorkspacePath(root, target, true, Alkaid0DirName)
}

// ensureWorkspacePath 是上面两个入口的共同实现。
// allowAlkaid0Scratch 只对 Alkaid0DirName 这一层分量生效：路径里其它受保护分量、
// 以及 .alkaid0 下非临时目录的内容仍然照常拒绝。
func ensureWorkspacePath(root, target string, allowAlkaid0Scratch bool, deniedComponents ...string) error {
	if root == "" || target == "" {
		return fmt.Errorf("empty path")
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		realRoot = filepath.Clean(root)
	}
	cleanTarget := filepath.Clean(target)

	// 1) 词法检查
	if rel, relErr := filepath.Rel(realRoot, cleanTarget); relErr == nil {
		if err := checkDeniedComponentsOpts(rel, deniedComponents, allowAlkaid0Scratch); err != nil {
			return err
		}
	}

	// 2) 跟随符号链接后的检查
	check := cleanTarget
	for {
		resolved, err := filepath.EvalSymlinks(check)
		if err == nil {
			rel, relErr := filepath.Rel(realRoot, resolved)
			if relErr != nil || escapesRoot(rel) {
				return fmt.Errorf("path escapes the workspace via symlink: %s", target)
			}
			// 已解析部分 + 还不存在的剩余部分拼起来再做分量检查：目标常常是
			// "已存在的目录 + 待新建的文件"（.alkaid0/temps/new.txt 里的 temps 还不存在），
			// 只看已解析前缀会丢掉紧跟 .alkaid0 的那一层分量。
			if rest, rerr := filepath.Rel(check, cleanTarget); rerr == nil && rest != "." {
				rel = filepath.Join(rel, rest)
			}
			return checkDeniedComponentsOpts(rel, deniedComponents, allowAlkaid0Scratch)
		}
		parent := filepath.Dir(check)
		if parent == check {
			// 已回溯到文件系统根：target 及其祖先都不存在，
			// 没有任何已存在的链接可被跟随，按安全处理。
			return nil
		}
		check = parent
	}
}

// escapesRoot 判断相对路径是否指向 root 之外。
func escapesRoot(rel string) bool {
	if rel == ".." {
		return true
	}
	return strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Alkaid0DirName 是 alkaid0 在工作区里维护的元数据目录名。
const Alkaid0DirName = ".alkaid0"

// Alkaid0ScratchDirs 是 <workspace>/.alkaid0 下对 AI 开放的临时目录
// （相对 .alkaid0，大小写不敏感）。
//
// 只有它们例外：.alkaid0 的其它内容（会话数据库、MEMORY.md、已启用技能的
// 链接目录、图片库、项目 override）继续保持不可读写。temp 是沙盒策略里
// 自动创建并登记为可读写的临时目录；temps 是历史/习惯写法里的复数别名，
// 不额外建目录，存在时同样放行。
var Alkaid0ScratchDirs = []string{"temp", "temps"}

// IsAlkaid0ScratchDirName 判断目录名是否为 .alkaid0 下的临时目录（大小写不敏感）。
func IsAlkaid0ScratchDirName(name string) bool {
	for _, d := range Alkaid0ScratchDirs {
		if strings.EqualFold(name, d) {
			return true
		}
	}
	return false
}

// checkDeniedComponents 检查相对路径中是否出现被保护的分量。
func checkDeniedComponents(rel string, denied []string) error {
	return checkDeniedComponentsOpts(rel, denied, false)
}

// checkDeniedComponentsOpts 在 checkDeniedComponents 之上增加 .alkaid0 临时目录例外。
//
// allowAlkaid0Scratch 为 true 时，`<...>/.alkaid0/<temp|temps>/...` 里紧跟在
// .alkaid0 后面的那一层分量被跳过；路径中更深的 .alkaid0 以及其它受保护分量
// 仍逐个检查，因此 `.alkaid0/temp/.alkaid0/x` 依旧被拒绝。
func checkDeniedComponentsOpts(rel string, denied []string, allowAlkaid0Scratch bool) error {
	if len(denied) == 0 || rel == "" || rel == "." {
		return nil
	}
	parts := strings.FieldsFunc(rel, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	for i, part := range parts {
		for _, d := range denied {
			if d == "" || !strings.EqualFold(part, d) {
				continue
			}
			if allowAlkaid0Scratch && strings.EqualFold(d, Alkaid0DirName) &&
				i+1 < len(parts) && IsAlkaid0ScratchDirName(parts[i+1]) {
				break
			}
			return fmt.Errorf("access to %s directory is not allowed", d)
		}
	}
	return nil
}
