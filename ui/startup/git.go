package startup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/cxykevin/alkaid0/config"
	"github.com/cxykevin/alkaid0/internal/configutil"
)

func ensureGlobalGitIgnore() {
	ensureGlobalGitIgnoreFor(config.Path())
}

// ensureGlobalGitIgnoreFor 以给定配置文件路径定位初始化标记。
// 单独抽出便于测试注入，避免依赖 config.Path() 的进程级缓存。
func ensureGlobalGitIgnoreFor(configFile string) {
	markerPath, err := gitInitMarkerPathFor(configFile)
	if err != nil {
		logger.Warn("resolve git init marker path failed: %v", err)
		return
	}
	initialized := false
	if markerPath != "" {
		if _, err := os.Stat(markerPath); err == nil {
			initialized = true
		}
	}

	gitPath, fromConfig, err := getGitGlobalExcludePath()
	if err != nil {
		logger.Warn("git global excludesfile resolve failed: %v", err)
		return
	}

	if gitPath == "" {
		return
	}

	expanded := configutil.ExpandPath(gitPath)
	if expanded == "" {
		return
	}

	if err := ensureIgnoreFile(expanded); err != nil {
		logger.Warn("ensure gitignore file failed: %v", err)
		return
	}

	if err := appendIgnoreIfMissing(expanded); err != nil {
		logger.Warn("append gitignore entry failed: %v", err)
		return
	}

	// 已经初始化过（marker 存在）：上面的幂等补缺已把新增默认条目写进去，
	// 不再重复设置 git 全局配置、也不重写 marker。
	if initialized {
		return
	}

	if !fromConfig {
		// 修改用户全局 git 配置前明确记录，便于用户知晓并可手动还原
		logger.Info("setting git --global core.excludesfile to %s (by alkaid0)", expanded)
		if err := setGitGlobalExcludePath(expanded); err != nil {
			logger.Warn("set git global excludesfile failed: %v", err)
			return
		}
	}

	if markerPath != "" {
		if err := writeGitInitMarker(markerPath); err != nil {
			logger.Warn("write git init marker failed: %v", err)
			return
		}
	}
}

func gitInitMarkerPath() (string, error) {
	return gitInitMarkerPathFor(config.Path())
}

func gitInitMarkerPathFor(configFile string) (string, error) {
	if configFile == "" {
		return "", nil
	}
	expanded := configutil.ExpandPath(configFile)
	if expanded == "" {
		return "", nil
	}
	return filepath.Join(filepath.Dir(expanded), "git-inited.txt"), nil
}

func writeGitInitMarker(path string) error {
	logger.Info("write git init marker: %s", path)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	return file.Close()
}

func getGitGlobalExcludePath() (string, bool, error) {
	// 先尝试系统级配置 (--system)，再尝试用户级配置 (--global)
	// 哪个报错了就静默写日志继续
	for _, scope := range []string{"--system", "--global"} {
		if value, ok := readGitConfigValue(scope, "core.excludesfile"); ok {
			logger.Info("git config %s core.excludesfile: %s", scope, value)
			return value, true, nil
		} else {
			logger.Debug("git config %s core.excludesfile not found", scope)
		}
	}

	defaultPath := defaultGitExcludePath()
	if defaultPath != "" {
		expanded := configutil.ExpandPath(defaultPath)
		if expanded != "" {
			if _, err := os.Stat(expanded); err == nil {
				logger.Info("git core.excludesfile: %s", defaultPath)
				return defaultPath, false, nil
			}
		}
	}

	logger.Info("git core.excludesfile: ~/.gitignore(default)")
	return "~/.gitignore", false, nil
}

func defaultGitExcludePath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "git", "ignore")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "git", "ignore")
}

func readGitConfigValue(scope string, key string) (string, bool) {
	cmd := exec.Command("git", "config", scope, key)
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	val := strings.TrimSpace(string(out))
	if val == "" {
		return "", false
	}
	return val, true
}

func setGitGlobalExcludePath(path string) error {
	cmd := exec.Command("git", "config", "--global", "core.excludesfile", path)
	return cmd.Run()
}

func ensureIgnoreFile(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	logger.Info("write gitignore file: %s", path)
	return file.Close()
}

func appendIgnoreIfMissing(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	content := string(data)

	// 逐条判断缺失项，只补缺失的部分（gitignore 幂等）：
	// 既避免已含旧条目时提前返回导致新条目永不生效，也避免整块追加产生重复。
	missing := make([]string, 0, len(alkaid0IgnoreEntries))
	for _, entry := range alkaid0IgnoreEntries {
		if !strings.Contains(content, entry) {
			missing = append(missing, entry)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	content = strings.TrimRight(content, "\n") + "\n# alkaid0\n" + strings.Join(missing, "\n") + "\n"
	logger.Info("append gitignore file")
	return os.WriteFile(path, []byte(content), 0644)
}
