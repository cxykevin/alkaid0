package codebase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/context/lsp"
	"github.com/cxykevin/alkaid0/context/outline"
)

// ---------------------------------------------------------------------------
// 索引进度状态（向前端广播）
// ---------------------------------------------------------------------------

// IndexStatus 索引进度状态
type IndexStatus struct {
	Total       int    `json:"total"`
	Processed   int    `json:"processed"`
	Remaining   int    `json:"remaining"`
	CurrentFile string `json:"currentFile"`
	Status      string `json:"status"` // "scanning" | "indexing" | "completed" | "error"
	Error       string `json:"error,omitempty"`
	// Truncated 扫描因文件总数上限提前结束；Note 是给客户端/用户看的说明。
	Truncated bool   `json:"truncated,omitempty"`
	Note      string `json:"note,omitempty"`
}

// indexingLocks 防止同一目录并发索引
var indexingLocks = make(map[string]bool)
var indexingLocksMu sync.Mutex

// indexCancels 存储每个正在索引目录的取消函数
var indexCancels = make(map[string]context.CancelFunc)
var indexCancelsMu sync.Mutex

// currentIndexStatuses 存储每个目录的最新索引进度
var currentIndexStatuses = make(map[string]IndexStatus)
var currentIndexStatusesMu sync.Mutex

// GetIndexStatus 返回指定目录的索引状态。
// 索引进行中返回实时进度；索引完成后保留最终状态（completed/error）。
// nil 表示该目录从未索引过。
func GetIndexStatus(directory string) *IndexStatus {
	absPath, err := filepath.Abs(directory)
	if err != nil {
		return nil
	}
	currentIndexStatusesMu.Lock()
	defer currentIndexStatusesMu.Unlock()
	status, ok := currentIndexStatuses[absPath]
	if !ok {
		return nil
	}
	return &status
}

// CancelIndex 取消指定目录正在进行的索引。
// 除取消 RunIndex 的 ctx（停止扫描与进度轮询）外，还停止 embedding worker
// 并清空队列——否则 worker 在 context.Background() 上独立运行，
// 会继续消费队列调用嵌入 API，导致 cancel 后 embedding 仍在跑。
func CancelIndex(directory string) error {
	absPath, err := filepath.Abs(directory)
	if err != nil {
		return err
	}
	indexCancelsMu.Lock()
	if cancel, ok := indexCancels[absPath]; ok {
		cancel()
		delete(indexCancels, absPath)
	}
	indexCancelsMu.Unlock()

	// 停止 worker + 清空队列（含未消费任务），终止后续 embedding 处理
	return StopDirectory(directory)
}

// ---------------------------------------------------------------------------
// 跳过规则
// ---------------------------------------------------------------------------

// skipDirs 始终跳过的目录名
var skipDirs = map[string]bool{
	".git":         true,
	".alkaid0":     true,
	"node_modules": true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	"target":       true,
	"vendor":       true,
	".next":        true,
	".nuxt":        true,
	".svelte-kit":  true,
	"dist":         true,
	"build":        true,
	"bin":          true,
	"obj":          true,
	".svn":         true,
	".hg":          true,
	".tox":         true,
	".eggs":        true,
	"eggs":         true,
	".cache":       true,
	".npm":         true,
	".yarn":        true,
	".bundle":      true,
	".serverless":  true,
	".terraform":   true,
	"third_party":  true,
}

// ---------------------------------------------------------------------------
// 索引规模与目录范围限制（防止对系统目录/用户大目录建索引把进程撑爆）
// ---------------------------------------------------------------------------

const (
	// maxIndexFileRunes 单个文件最多进入索引的字符数（超出截断，按 UTF-8 边界）。
	maxIndexFileRunes = 100000
)

var (
	// maxIndexFiles 单次全量索引最多收集的文件数；超出后停止扫描，只索引已收集部分。
	// 用 var 是为了让测试能注入更小的上限；生产值 20000。
	maxIndexFiles = 20000
	// maxDirEntries 单个目录的直接子项上限；超过即判定该目录不该被索引
	// （系统目录、依赖缓存、容器层数据等），整个索引立即终止并报错。
	maxDirEntries = 10000
)

// ErrTooManyEntries 单个目录的直接子项数超过 maxDirEntries。
var ErrTooManyEntries = errors.New("directory contains too many entries")

// blockedIndexSubtrees 整棵子树都不允许索引的系统目录：里面不会有独立代码库，
// 而遍历它们（/etc 配置、/proc 内核视图、/dev 设备节点等）可能直接撑爆内存。
//
// /var 只在根目录级别拒绝：macOS 的临时目录（/var/folders/...）与 /var/lib 下的
// 测试目录是合法的索引目标，整棵拒绝会让正常测试/项目无法索引。
var blockedIndexSubtrees = []string{"/etc", "/proc", "/sys", "/dev", "/run"}

// blockedIndexRootsExact 只拒绝目录本身（其下的具体项目仍可索引）。
var blockedIndexRootsExact = map[string]bool{
	"/": true, "/home": true, "/Users": true, "/root": true, "/var": true,
	"/mnt": true, "/media": true, "/srv": true, "/opt": true, "/tmp": true,
}

// blockedUserSubdirs 用户家目录下不允许索引的常见“大杂烩”目录。
// 整棵子树都拒绝：/home/alice/Desktop、/home/alice/Downloads/... 等。
var blockedUserSubdirs = map[string]bool{
	"desktop": true, "downloads": true, "download": true, "documents": true,
	"music": true, "videos": true, "pictures": true, "photos": true,
	"public": true, "templates": true,
	"桌面": true, "下载": true, "文档": true, "图片": true,
	"音乐": true, "视频": true, "模板": true, "公共": true,
}

// isUserContainerName 判断某一路径段是否“用户集合目录”（家目录的父级）。
func isUserContainerName(name string) bool {
	switch strings.ToLower(name) {
	case "home", "users", "user", "用户":
		return true
	}
	return false
}

// checkIndexRoot 判断 cwd 是否允许建立代码库索引。
//
// 索引是实现上下文检索的基础，但根目录/家目录/系统目录一旦被索引，就会把
// 整盘文件（docker overlay、系统配置、桌面文件）读入内存——实测可在数十分钟内
// 把 7 GiB 的机器连同 swap 打满并被内核 OOM killer 杀掉。这里在扫描前直接拒绝。
func checkIndexRoot(absCwd string) error {
	slash := filepath.ToSlash(filepath.Clean(absCwd))
	if slash == "/" {
		return fmt.Errorf("refusing to index %s: filesystem root is too broad", slash)
	}
	// Windows 盘符根（C:\）同样拒绝。
	if vol := filepath.VolumeName(absCwd); vol != "" &&
		strings.Trim(slash, "/") == strings.Trim(filepath.ToSlash(vol), "/") {
		return fmt.Errorf("refusing to index %s: filesystem root is too broad", slash)
	}
	if blockedIndexRootsExact[slash] {
		return fmt.Errorf("refusing to index %s: system-wide directory is too broad", slash)
	}
	for _, sub := range blockedIndexSubtrees {
		if slash == sub || strings.HasPrefix(slash, sub+"/") {
			return fmt.Errorf("refusing to index %s: %s is excluded from codebase indexing", slash, sub)
		}
	}

	parts := strings.Split(strings.Trim(slash, "/"), "/")
	// 家目录本身：/home/alice、/Users/alice、/mnt/xdata/user/alice。
	// 末段是目录自身（可能就是用户名），所以容器名只在非末段中判断。
	for i, p := range parts {
		if i == len(parts)-1 {
			continue
		}
		if !isUserContainerName(p) {
			continue
		}
		if len(parts)-i-1 == 1 {
			return fmt.Errorf("refusing to index %s: user home directory is too broad", slash)
		}
	}
	// 家目录下的大目录（含其整棵子树）。
	for i, p := range parts {
		if i < 2 || !blockedUserSubdirs[strings.ToLower(p)] {
			continue
		}
		if isUserContainerName(parts[i-2]) {
			return fmt.Errorf("refusing to index %s: personal data directory is not a codebase", slash)
		}
	}
	return nil
}

// shouldSkipIndexDir 判断遍历中遇到的目录是否整体跳过。
func shouldSkipIndexDir(absDir string) bool {
	slash := filepath.ToSlash(absDir)
	// docker/containerd 的 overlay 数据：每个镜像层都是一份完整文件系统副本
	// （.../overlay2/<id>/diff/usr/...），不可能包含工作区源码。
	if strings.Contains(slash, "/overlay2/") {
		return true
	}
	for _, sub := range blockedIndexSubtrees {
		if slash == sub || strings.HasPrefix(slash, sub+"/") {
			return true
		}
	}
	return false
}

// truncateRunes 把内容截断到最多 max 个字符（rune），保持 UTF-8 边界。
func truncateRunes(content []byte, max int) []byte {
	if max <= 0 || len(content) == 0 {
		return content
	}
	count := 0
	for off := 0; off < len(content); {
		_, size := utf8.DecodeRune(content[off:])
		if size <= 0 {
			return content
		}
		if count == max {
			return content[:off]
		}
		count++
		off += size
	}
	return content
}

// privacyFiles 隐私文件名（精确匹配）
var privacyFiles = map[string]bool{
	".env":             true,
	".env.local":       true,
	".env.production":  true,
	".env.development": true,
	".env.example":     true,
}

// privacyExts 隐私文件扩展名
var privacyExts = map[string]bool{
	".pem":    true,
	".key":    true,
	".cert":   true,
	".crt":    true,
	".pub":    true,
	".gpg":    true,
	".pgp":    true,
	".secret": true,
}

// privacyNamePrefixes 隐私文件名前缀
var privacyNamePrefixes = []string{
	"id_rsa",
	"id_dsa",
	"id_ecdsa",
	"id_ed25519",
	"credentials",
	"secret",
	"oauth",
}

// ---------------------------------------------------------------------------
// gitignore 解析与匹配（手动实现，不依赖 git 命令）
// ---------------------------------------------------------------------------

// gitignorePattern 单条 gitignore 规则
type gitignorePattern struct {
	pattern  string
	negate   bool // 以 ! 开头
	dirOnly  bool // 以 / 结尾，仅匹配目录
	rooted   bool // 以 / 开头，从根目录匹配
	hasSlash bool // 模式中包含 /
	// base 该规则所属 .gitignore 相对索引根目录的路径（""=根目录规则）。
	// 嵌套 .gitignore 中的 /foo、a/b 等锚定规则只相对其所在目录生效，
	// 匹配前必须把路径换算到该目录下；否则子目录里的 /build 会被当成根锚定
	// 规则——既漏忽略子目录目标，又误忽略根目录下的同名路径。
	base string
}

// loadGitignore 加载 .gitignore 文件
func loadGitignore(dir string) []gitignorePattern {
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return nil
	}
	return parseGitignore(string(data))
}

// parseGitignore 解析 .gitignore 内容为规则列表
func parseGitignore(content string) []gitignorePattern {
	lines := strings.Split(content, "\n")
	patterns := make([]gitignorePattern, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// 处理尾部空格转义（\\ 保留空格）
		if strings.HasSuffix(line, "\\ ") {
			line = line[:len(line)-2] + " "
		}

		negate := strings.HasPrefix(line, "!")
		if negate {
			line = line[1:]
		}

		dirOnly := strings.HasSuffix(line, "/")
		if dirOnly {
			line = strings.TrimSuffix(line, "/")
		}

		rooted := strings.HasPrefix(line, "/")
		if rooted {
			line = line[1:]
		}

		hasSlash := strings.Contains(line, "/")

		// 转义 filepath.Match 中的特殊字符保持字面意义
		// gitignore 语法中只有 * ? [ ] 是通配符，其余需转义
		patterns = append(patterns, gitignorePattern{
			pattern:  line,
			negate:   negate,
			dirOnly:  dirOnly,
			rooted:   rooted,
			hasSlash: hasSlash,
		})
	}
	return patterns
}

// matchGitignore 判断路径是否匹配 gitignore 规则
func matchGitignore(patterns []gitignorePattern, path string, isDir bool) bool {
	normalized := normalizePath(path)
	matched := false
	for _, p := range patterns {
		if p.dirOnly && !isDir {
			continue
		}
		// 嵌套 .gitignore 的规则只作用于其所在目录子树，换算后再匹配
		rel, ok := pathUnderBase(normalized, p.base)
		if !ok {
			continue
		}
		if matchPattern(p, rel) {
			if p.negate {
				return false
			}
			matched = true
		}
	}
	return matched
}

// pathUnderBase 返回 path 相对规则基准目录（.gitignore 所在目录）的路径；
// path 不在该基准目录下时 ok=false，表示该规则不适用。
func pathUnderBase(path, base string) (string, bool) {
	if base == "" {
		return path, true
	}
	if path == base {
		return "", true
	}
	if strings.HasPrefix(path, base+"/") {
		return path[len(base)+1:], true
	}
	return "", false
}

// withBase 为同一 .gitignore 中的规则统一设置基准目录
func withBase(patterns []gitignorePattern, base string) []gitignorePattern {
	if base == "" {
		return patterns
	}
	for i := range patterns {
		patterns[i].base = base
	}
	return patterns
}

// relDir 返回 dir 相对 root 的斜杠路径；dir 不在 root 之下时返回 ""
func relDir(root, dir string) string {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "" || rel == "." {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	return rel
}

// normalizePath 将路径统一为使用 / 分隔符，移除末尾 /
func normalizePath(path string) string {
	path = filepath.ToSlash(path)
	path = strings.TrimSuffix(path, "/")
	return path
}

// matchPattern 判断路径是否匹配单条 gitignore 模式
func matchPattern(p gitignorePattern, path string) bool {
	pattern := p.pattern

	// 处理 ** 通配符
	if strings.Contains(pattern, "**") {
		return matchDoubleStar(pattern, path)
	}

	if !p.hasSlash && !p.rooted {
		// 无斜杠且不以 / 开头：匹配文件名或任意路径段
		_, name := filepath.Split(path)
		if ok, _ := filepath.Match(pattern, name); ok {
			return true
		}
		// 也检查路径的每个段
		for part := range strings.SplitSeq(path, "/") {
			if ok, _ := filepath.Match(pattern, part); ok {
				return true
			}
		}
		return false
	}

	if p.rooted {
		// 以 / 开头：从根目录匹配
		if path == pattern {
			return true
		}
		if strings.HasPrefix(path, pattern+"/") {
			return true
		}
		// filepath.Match 也尝试一次
		if ok, _ := filepath.Match(pattern, path); ok {
			return true
		}
		return false
	}

	// 包含斜杠（非根）：匹配完整路径或后缀
	if ok, _ := filepath.Match(pattern, path); ok {
		return true
	}
	if path == pattern {
		return true
	}
	if strings.HasSuffix(path, "/"+pattern) {
		return true
	}
	return false
}

// matchDoubleStar 处理包含 ** 的 gitignore 模式
func matchDoubleStar(pattern, path string) bool {
	// ** 单独：匹配所有
	if pattern == "**" {
		return true
	}

	// **/foo：在任何层级匹配 foo
	if strings.HasPrefix(pattern, "**/") {
		suffix := pattern[3:]
		if strings.HasSuffix(path, "/"+suffix) || path == suffix {
			return true
		}
		if ok, _ := filepath.Match(suffix, filepath.Base(path)); ok {
			return true
		}
		// 检查每一段
		for part := range strings.SplitSeq(path, "/") {
			if ok, _ := filepath.Match(suffix, part); ok {
				return true
			}
		}
		return false
	}

	// a/**/b：a 和 b 之间的任意层级
	if strings.Contains(pattern, "/**/") {
		parts := strings.SplitN(pattern, "/**/", 2)
		prefix, suffix := parts[0], parts[1]
		if !strings.HasPrefix(path, prefix+"/") {
			return false
		}
		tail := path[len(prefix)+1:]
		if strings.HasSuffix(tail, suffix) || strings.HasSuffix(tail, "/"+suffix) {
			return true
		}
		if ok, _ := filepath.Match(suffix, filepath.Base(tail)); ok {
			return true
		}
		return false
	}

	// foo/**：匹配 foo 下所有内容
	if strings.HasSuffix(pattern, "/**") {
		prefix := pattern[:len(pattern)-3]
		if path == prefix {
			return true
		}
		return strings.HasPrefix(path, prefix+"/")
	}

	return false
}

// ---------------------------------------------------------------------------
// 文件过滤
// ---------------------------------------------------------------------------

// getWhitelistExts 从 LSP 配置中获取白名单扩展名集
func getWhitelistExts(workdir string) map[string]bool {
	exts := lsp.SupportedExtensionsFor(workdir)
	m := make(map[string]bool, len(exts))
	for _, ext := range exts {
		m[ext] = true
	}
	return m
}

// isBinary 检测数据是否为二进制（前 8KB 中是否有空字节）
func isBinary(data []byte) bool {
	const maxCheck = 8192
	checkLen := min(len(data), maxCheck)
	return slices.Contains(data[:checkLen], 0)
}

// isPrivacyFile 检查文件路径是否为隐私文件
func isPrivacyFile(path string) bool {
	base := filepath.Base(path)
	if privacyFiles[base] {
		return true
	}
	if privacyExts[filepath.Ext(base)] {
		return true
	}
	baseLower := strings.ToLower(base)
	for _, prefix := range privacyNamePrefixes {
		if strings.HasPrefix(baseLower, prefix) {
			return true
		}
	}
	return false
}

// syntheticPathPrefixes 由索引流程合成、不对应磁盘文件的条目路径前缀
// （见 server/actions/index_extras.go 的 tempfs/<chatID>/<path> 与 chathistory/<chatID>）。
var syntheticPathPrefixes = []string{"tempfs/", "chathistory/"}

// isSyntheticPath 判断是否为非磁盘来源的合成索引路径
func isSyntheticPath(relPath string) bool {
	for _, prefix := range syntheticPathPrefixes {
		if strings.HasPrefix(relPath, prefix) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 主索引函数
// ---------------------------------------------------------------------------

// throttledBroadcast 包装 broadcastFn，对频繁的进度更新做 0.2s 限流。
// "scanning" / "completed" / "error" 等关键状态始终立即通过。
func throttledBroadcast(fn func(IndexStatus)) func(IndexStatus) {
	var mu sync.Mutex
	var last time.Time

	return func(s IndexStatus) {
		switch s.Status {
		case "scanning", "completed", "error":
			mu.Lock()
			fn(s)
			last = time.Now()
			mu.Unlock()
			return
		}

		mu.Lock()
		defer mu.Unlock()
		if time.Since(last) >= 200*time.Millisecond {
			fn(s)
			last = time.Now()
		}
	}
}

// truncateContent 按文件类型限制索引内容行数
func truncateContent(ext string, content []byte) []byte {
	lines := bytes.Split(content, []byte{'\n'})
	switch ext {
	case ".txt":
		if len(lines) > 5 {
			lines = lines[:5]
		}
	case ".json":
		// 使用 JSON5 清洗后格式化（支持注释、结尾逗号、顶层数组/字符串）
		if cleaned := cleanJSON5(string(content)); cleaned != "" {
			var buf bytes.Buffer
			if err := json.Indent(&buf, []byte(cleaned), "", "  "); err == nil {
				content = buf.Bytes()
				lines = bytes.Split(content, []byte{'\n'})
			}
		}
		if len(lines) > 20 {
			lines = lines[:20]
		}
	case ".jsonl":
		// jsonl：取第一行格式化，取前10行，最大500字符
		firstLine := content
		if before, _, ok := bytes.Cut(content, []byte{'\n'}); ok {
			firstLine = before
		}
		if cleaned := cleanJSON5(string(firstLine)); cleaned != "" {
			var buf bytes.Buffer
			if err := json.Indent(&buf, []byte(cleaned), "", "  "); err == nil {
				formatted := buf.Bytes()
				formattedLines := bytes.Split(formatted, []byte{'\n'})
				if len(formattedLines) > 10 {
					formattedLines = formattedLines[:10]
				}
				out := bytes.Join(formattedLines, []byte{'\n'})
				if len(out) > 500 {
					out = out[:500]
				}
				lines = bytes.Split(out, []byte{'\n'})
			}
		}
	case ".toml", ".ini":
		// 用正则提取顶层配置 key=value 和 [section] 结构，每个 section 至多3行
		reKV := regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9._-]*)\s*=`)
		var tomlLines [][]byte
		secLines := 0 // 当前 section 已保留的行数
		for _, raw := range lines {
			s := strings.TrimSpace(string(raw))
			if s == "" {
				continue
			}
			if strings.HasPrefix(s, "#") || strings.HasPrefix(s, ";") {
				tomlLines = append(tomlLines, []byte(s))
				continue
			}
			if strings.HasPrefix(s, "[") {
				secLines = 0
				tomlLines = append(tomlLines, []byte(s))
				continue
			}
			if reKV.MatchString(s) && secLines < 3 {
				secLines++
				tomlLines = append(tomlLines, []byte(s))
			}
		}
		if len(tomlLines) > 30 {
			tomlLines = tomlLines[:30]
		}
		lines = tomlLines
	case ".md", ".mdx":
		// Markdown/MDX：只提取 h1-h3 标题行（保留 # 前缀便于搜索区分层级）
		reHeading := regexp.MustCompile(`^#{1,3}\s`)
		var mdLines [][]byte
		for _, raw := range lines {
			s := string(raw)
			if reHeading.MatchString(s) {
				mdLines = append(mdLines, raw)
			}
		}
		if len(mdLines) > 30 {
			mdLines = mdLines[:30]
		}
		lines = mdLines
	case ".makefile":
		// Makefile：提取 target 定义行和第一个命令
		reTarget := regexp.MustCompile(`^[a-zA-Z0-9_.-]+:`)
		var mkLines [][]byte
		for _, raw := range lines {
			s := string(raw)
			if strings.HasPrefix(s, "\t") && len(mkLines) > 0 && len(mkLines) < 50 {
				mkLines = append(mkLines, raw)
				continue
			}
			if reTarget.MatchString(s) && len(mkLines) < 50 {
				mkLines = append(mkLines, raw)
			}
		}
		if len(mkLines) > 30 {
			mkLines = mkLines[:30]
		}
		lines = mkLines
	case ".dockerfile":
		// Dockerfile：提取指令行
		reDocker := regexp.MustCompile(`^(FROM|RUN|CMD|COPY|ADD|ENV|EXPOSE|ENTRYPOINT|LABEL|WORKDIR|ARG|VOLUME|USER|SHELL|STOPSIGNAL|HEALTHCHECK|MAINTAINER)\b`)
		var dfLines [][]byte
		for _, raw := range lines {
			if len(dfLines) >= 30 {
				break
			}
			s := strings.TrimSpace(string(raw))
			if reDocker.MatchString(s) {
				dfLines = append(dfLines, []byte(s))
			}
		}
		lines = dfLines
	case ".license":
		// LICENSE：只取前 5 行（标准许可证模板头）
		if len(lines) > 5 {
			lines = lines[:5]
		}
	case ".yaml", ".yml":
		if len(lines) > 20 {
			lines = lines[:20]
		}
	}
	return bytes.Join(lines, []byte{'\n'})
}

// cleanJSON5 将 JSON5 内容清洗为标准 JSON，移除注释和结尾逗号。
// 支持顶层对象 {}、数组 []、字符串 ""、数字等所有 JSON5 类型。
func cleanJSON5(input string) string {
	var out strings.Builder
	out.Grow(len(input))

	inStr := false     // 是否在字符串中
	strChar := byte(0) // 当前字符串界定符 ' 或 "
	escaped := false   // 是否刚遇到反斜杠

	// 多行注释状态
	inBlockComment := false
	// 单行注释状态（到行尾）
	inLineComment := false

	flush := func(b byte) {
		out.WriteByte(b)
	}

	for i := 0; i < len(input); i++ {
		ch := input[i]

		// ---- 字符串处理（优先于注释） ----
		if inBlockComment {
			if ch == '*' && i+1 < len(input) && input[i+1] == '/' {
				i++ // 跳过 /
				inBlockComment = false
			}
			continue
		}

		if inLineComment {
			if ch == '\n' {
				inLineComment = false
				flush('\n')
			}
			continue
		}

		if inStr {
			flush(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' && !escaped {
				escaped = true
				continue
			}
			if ch == strChar {
				inStr = false
			}
			continue
		}

		// ---- 注释检测（不在字符串内） ----
		if ch == '/' && i+1 < len(input) {
			next := input[i+1]
			if next == '/' {
				inLineComment = true
				i++ // 跳过第二个 /
				continue
			}
			if next == '*' {
				inBlockComment = true
				i++ // 跳过 *
				continue
			}
		}

		// ---- 字符串开始 ----
		if ch == '"' || ch == '\'' {
			inStr = true
			strChar = ch
			flush(ch)
			continue
		}

		// ---- 逗号处理 ----
		if ch == ',' {
			// 向前扫描（跳过空白），判断是否在 } 或 ] 前
			// 若是则跳过此逗号（清理结尾逗号）
			j := i + 1
			for j < len(input) {
				ws := input[j]
				if ws == ' ' || ws == '\t' || ws == '\n' || ws == '\r' {
					j++
					continue
				}
				break
			}
			if j < len(input) && (input[j] == '}' || input[j] == ']') {
				continue // 跳过结尾逗号
			}
		}

		flush(ch)
	}

	return out.String()
}

// RunIndex 扫描 cwd 下的合规文件，逐个提取 LSP 符号并提交嵌入任务。
// broadcastFn 可选，每次状态变更时调用以广播进度。
func RunIndex(ctx context.Context, cwd string, broadcastFn func(IndexStatus)) error {
	if broadcastFn == nil {
		broadcastFn = func(IndexStatus) {}
	}
	broadcastFn = throttledBroadcast(broadcastFn)

	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return fmt.Errorf("abs cwd: %w", err)
	}

	// 系统目录/家目录/根目录不允许建索引：它们会把整盘内容读入内存并拖垮进程。
	// 放在白名单检查之前，保证"拒绝"比"LSP 未配置"更早、更明确地暴露。
	if err := checkIndexRoot(absCwd); err != nil {
		broadcastFn(IndexStatus{Status: "error", Error: err.Error()})
		return err
	}

	whitelist := getWhitelistExts(cwd)
	if len(whitelist) == 0 {
		return fmt.Errorf("no supported extensions found (LSP not configured)")
	}

	gi := loadGitignore(cwd)

	// 嵌套 .gitignore 支持：按目录缓存规则（父级规则 + 本目录 .gitignore 叠加），
	// 避免仅加载根目录规则导致子目录的忽略规则失效、敏感文件被扫描入库
	dirRules := map[string][]gitignorePattern{cwd: gi}
	var getRules func(dir string) []gitignorePattern
	getRules = func(dir string) []gitignorePattern {
		if rules, ok := dirRules[dir]; ok {
			return rules
		}
		base := getRules(filepath.Dir(dir))
		rules := make([]gitignorePattern, 0, len(base)+8)
		rules = append(rules, base...)
		rules = append(rules, withBase(loadGitignore(dir), relDir(cwd, dir))...)
		dirRules[dir] = rules
		return rules
	}

	// 防止同一目录并发索引。必须先占锁再注册 cancel：
	// 若先注册后判锁，被拒绝的第二次 RunIndex 会覆盖第一次的活动 cancel 句柄，
	// /index cancel 便只能取消那个已返回的第二次调用，真正在跑的索引无法停止。
	indexingLocksMu.Lock()
	if indexingLocks[absCwd] {
		indexingLocksMu.Unlock()
		return fmt.Errorf("index already running for %s", absCwd)
	}
	indexingLocks[absCwd] = true
	indexingLocksMu.Unlock()

	// 创建可取消的 context 用于 /index cancel
	ctx, cancel := context.WithCancel(ctx)
	indexCancelsMu.Lock()
	indexCancels[absCwd] = cancel
	indexCancelsMu.Unlock()

	defer func() {
		// 先删 cancel 再放锁：反序会让新的 RunIndex 在两步之间拿到锁并注册
		// 自己的 cancel，随后被这里的清理误删。
		indexCancelsMu.Lock()
		delete(indexCancels, absCwd)
		indexCancelsMu.Unlock()
		indexingLocksMu.Lock()
		delete(indexingLocks, absCwd)
		indexingLocksMu.Unlock()
		// 不删除 currentIndexStatuses：保留最终状态（completed/error/进度），
		// 供 /index status 查询最近一次索引结果。下次索引启动时会覆盖。
	}()

	// 包装 broadcastFn，同时保存最新状态供 /index status 查询
	innerFn := broadcastFn
	currentIndexStatusesMu.Lock()
	currentIndexStatuses[absCwd] = IndexStatus{Status: "scanning"}
	currentIndexStatusesMu.Unlock()
	broadcastFn = func(s IndexStatus) {
		currentIndexStatusesMu.Lock()
		currentIndexStatuses[absCwd] = s
		currentIndexStatusesMu.Unlock()
		innerFn(s)
	}

	// 读取已有的文件路径（增量的基数）
	existingPaths, _ := GetFilePaths(cwd) // 首次运行 DB 不存在时忽略错误
	existingPathSet := make(map[string]bool, len(existingPaths))
	for _, p := range existingPaths {
		existingPathSet[p] = true
	}
	scannedPaths := make(map[string]bool)

	// 记录本轮开始前已累计的嵌入失败数：终态只报告本轮新增的失败，
	// 避免上一轮遗留的计数把本轮状态永久标成 error。
	// （已有任务可能在扫描期间处理失败，因此基准必须在入队前取。）
	var failuresBefore int
	if db, err := getOrCreateDB(cwd); err == nil && db.queue != nil {
		_, _, _, failuresBefore = db.queue.Stats()
	}

	// -----------------------------------------------------------------------
	// 第一遍：遍历目录，收集合规文件
	// -----------------------------------------------------------------------

	type fileInfo struct {
		path    string
		relPath string
		content []byte
		// seq 第一遍扫描时该文件的刷新代次：处理前若已变化，说明扫描后文件被
		// 单文件刷新（edit/read）改写过，索引必须跳过，不能用旧内容覆盖新索引。
		seq uint64
	}
	var files []fileInfo
	// 每个目录已看到的直接子项数：超过 maxDirEntries 立即终止整个索引。
	dirEntryCount := make(map[string]int)
	limitReached := false

	walkErr := filepath.WalkDir(cwd, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil // 跳过无法访问的路径
		}

		relPath, err := filepath.Rel(absCwd, path)
		if err != nil {
			return nil
		}
		relPath = filepath.ToSlash(relPath)
		if relPath == "." {
			return nil
		}

		// 单目录条目上限：在任何跳过规则之前统计，避免"跳过规则很多的目录"被漏判。
		// 超过上限基本可以断定这里不是代码库（容器层、依赖缓存、系统数据），
		// 继续遍历只会把内存打满，因此立即终止整个索引并报错。
		parent := filepath.Dir(path)
		dirEntryCount[parent]++
		if dirEntryCount[parent] > maxDirEntries {
			return fmt.Errorf("%w: %s (> %d)", ErrTooManyEntries, parent, maxDirEntries)
		}

		// 符号链接一律跳过：WalkDir/lstat 看到的是链接本身（无法做越界判断），
		// 而 os.ReadFile 会跟随链接读到目标——工作区内一个指向外部的链接
		// 即可把工作区外（甚至隐私路径）的内容读入索引。
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}

		if d.IsDir() {
			// 系统目录子树与容器 overlay 数据整棵跳过（见 blockedIndexSubtrees）。
			// 用 absCwd+relPath 拼绝对路径：WalkDir 的 cwd 可能是相对路径。
			if shouldSkipIndexDir(filepath.Join(absCwd, filepath.FromSlash(relPath))) {
				return filepath.SkipDir
			}
			name := d.Name()
			// 跳过常见忽略目录和隐藏目录（. 和 .. 除外）
			if skipDirs[name] || (strings.HasPrefix(name, ".") && name != "." && name != "..") {
				return filepath.SkipDir
			}
			// gitignore 目录匹配（含该目录的嵌套规则）
			if rules := getRules(path); rules != nil && matchGitignore(rules, relPath+"/", true) {
				return filepath.SkipDir
			}
			return nil
		}

		// 1) 扩展名白名单（无扩展名文件通过文件名映射伪扩展名）
		ext := strings.ToLower(filepath.Ext(path))
		if ext == "" {
			if mapped, ok := lsp.GetFileNameExt(filepath.Base(path)); ok {
				ext = mapped
			}
		}
		if !whitelist[ext] {
			return nil
		}

		// 2) 隐私文件
		if isPrivacyFile(path) {
			return nil
		}

		// 3) gitignore 文件匹配（含所在目录的嵌套规则）
		if rules := getRules(filepath.Dir(path)); rules != nil && matchGitignore(rules, relPath, false) {
			return nil
		}

		// 4) 文件总数上限：达到后不再读取/收集，停止整个扫描（只索引已收集部分）。
		if len(files) >= maxIndexFiles {
			limitReached = true
			return filepath.SkipAll
		}

		// 5) 大小检查（> 2MB 跳过）
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > 2*1024*1024 {
			return nil
		}
		if info.Size() == 0 {
			return nil
		}

		// 6) 读取内容
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}

		// 7) 二进制检测
		if isBinary(content) {
			return nil
		}

		// 8) 内容截断：先按文件类型限制行数，再按字符数硬上限截断（保持 UTF-8 边界）
		content = truncateContent(ext, content)
		content = truncateRunes(content, maxIndexFileRunes)

		scannedPaths[relPath] = true
		files = append(files, fileInfo{
			path:    path,
			relPath: relPath,
			content: content,
			seq:     fileRefreshSeq(fileKey(cwd, relPath)),
		})
		return nil
	})
	if walkErr != nil {
		return fmt.Errorf("walk dir: %w", walkErr)
	}

	total := len(files)
	note := ""
	if limitReached {
		note = fmt.Sprintf("file limit reached: stopped scanning at %d files", maxIndexFiles)
	}
	broadcastFn(IndexStatus{
		Total:     total,
		Status:    "scanning",
		Truncated: limitReached,
		Note:      note,
	})

	// -----------------------------------------------------------------------
	// 第二遍：串行处理每个文件，提取符号并提交嵌入任务
	// -----------------------------------------------------------------------

	for i, f := range files {
		select {
		case <-ctx.Done():
			broadcastFn(IndexStatus{
				Status: "error",
				Error:  "cancelled",
			})
			return ctx.Err()
		default:
		}

		broadcastFn(IndexStatus{
			Total:       total,
			Processed:   i,
			Remaining:   total - i,
			CurrentFile: f.relPath,
			Status:      "indexing",
		})

		// 文件级锁：单文件刷新（edit/read 触发）正在写该文件时跳过——索引手里是
		// 第一遍扫描的旧内容，继续处理会把刚写入的新 BM25/大纲覆盖回去。
		key := fileKey(cwd, f.relPath)
		unlock, locked := tryLockFileForIndex(key)
		if !locked {
			continue
		}
		// 锁内再比对刷新代次：覆盖"扫描之后、加锁之前"刚被刷新的情况
		// （此时锁已释放，TryRLock 会成功，只能靠代次识别）。
		if fileRefreshSeq(key) != f.seq {
			unlock()
			continue
		}
		func() {
			defer unlock()

			// 文件级 hash 比对：文件内容未变则跳过整个文件（不跑 LSP、不入队）。
			// 自动索引多为增量场景（大部分文件未变），提前比对可省去这些文件的
			// LSP 提取与 gopls CPU 占用。文件内容不变则符号级内容也不变，
			// 符号级 hash 比对可安全跳过。
			content := string(f.content)
			// 内容未变且已有未过期大纲时整文件跳过；大纲缺失（首次启用该能力、
			// 或 .alkaid0/outline.sqlite 被删）仍然走一遍 LSP 补建大纲，
			// 嵌入入队随后仍会被符号级 hash 比对挡掉。
			if same, _ := CheckContentHash(cwd, f.relPath, "", content); same && outline.Cached(cwd, f.relPath) {
				return
			}

			// 尝试 LSP 提取符号
			symbols, lspErr := lsp.GetSymbols(cwd, f.path)
			if lspErr != nil || len(symbols) == 0 {
				// LSP 不可用或文件无符号：删除可能残留的大纲（它已不能代表当前文件）
				_ = outline.Drop(cwd, f.relPath)
				// 索引整个文件（文件级 hash 已在上方比对）
				_ = AddToQueue(cwd, EmbedTask{
					EmbedText:   content,
					FullContent: content,
					FilePath:    f.relPath,
					Symbol:      "",
					Tags:        []string{"file"},
				})
				return
			}

			// 提取活跃符号名列表
			activeSymbols := make([]string, 0, len(symbols))
			for _, sym := range symbols {
				activeSymbols = append(activeSymbols, sym.Name)
			}

			// 清理已删除的符号
			_ = CleanSymbols(cwd, f.relPath, activeSymbols)

			// 预生成结构大纲并落库（记录文件 mtime/size）：大文件 read 时直接命中，
			// 不必再现场跑一次 LSP；文件被外部修改后 mtime 不匹配，自动视为过期。
			_, _ = outline.Put(cwd, f.relPath, toOutlineSymbols(symbols))

			// 对每个符号创建嵌入任务（先查 hash，未变更则跳过）
			for _, sym := range symbols {
				embedText := sym.Signature
				if embedText == "" {
					embedText = sym.Code
				}
				if same, _ := CheckContentHash(cwd, f.relPath, sym.Name, embedText); !same {
					_ = AddToQueue(cwd, EmbedTask{
						EmbedText:   embedText,
						FullContent: sym.Code,
						FilePath:    f.relPath,
						Symbol:      sym.Name,
						Tags:        []string{sym.KindName},
					})
				}
			}

			// 同时索引整个文件（全局语义搜索兜底）。
			// 文件已确认变化（上方文件级比对通过），整文件记录需更新，直接入队。
			_ = AddToQueue(cwd, EmbedTask{
				EmbedText:   content,
				FullContent: content,
				FilePath:    f.relPath,
				Symbol:      "",
				Tags:        []string{"file"},
			})
		}()
	}

	// 删除已被移除的文件对应的索引条目。
	// 合成条目（tempfs/chathistory）不在磁盘上、无法被扫描到，跳过清理；
	// 否则每轮索引都会先把它们删掉（嵌入失败时即永久丢失，只能靠 extras 重新入队重建）。
	for p := range existingPathSet {
		if scannedPaths[p] || isSyntheticPath(p) {
			continue
		}
		_ = RemoveFile(cwd, p)
		_ = outline.Drop(cwd, p)
	}

	// 检查队列剩余与在途任务，广播 embedding 进度。
	// 必须同时判断 Processing：最后一条任务可能刚被 worker 取走（队列已空但
	// 仍在写入/统计失败），此时直接报终态会与真实结果不一致。
	ds0 := DirectoryStatus(cwd)
	if ds0.QueueLen > 0 || ds0.Processing > 0 {
		initQueueLen := ds0.QueueLen
		if initQueueLen <= 0 {
			initQueueLen = ds0.Processing
		}
		broadcastFn(IndexStatus{
			Total:     initQueueLen,
			Processed: 0,
			Remaining: ds0.QueueLen,
			Status:    "embedding",
		})
		// 后台轮询队列进度直到完成。
		// 绑定 RunIndex 的 ctx（可被 /index cancel 取消）。
		// 结束时不删除 currentIndexStatuses，保留完成的进度状态供 /index status 查询。
		go func() {
			for {
				select {
				case <-ctx.Done():
					// 索引被 /index cancel 取消：广播明确状态，避免 status 停留在
					// 最后一次 embedding 进度（看起来像卡住）。
					broadcastFn(IndexStatus{
						Status: "error",
						Error:  "cancelled",
					})
					return
				case <-time.After(500 * time.Millisecond):
				}
				ds := DirectoryStatus(cwd)
				// 用累计入队数（totalPushed）而非固定的 initQueueLen 计算进度。
				// RunIndex 返回后 indexTempfsAndChatHistory 会继续追加任务，
				// 固定基准会让 Processed=initQueueLen-QueueLen 变负、Remaining 超总数。
				total := ds.TotalPushed
				if total <= 0 {
					total = initQueueLen // 兜底
				}
				// 队列空且没有在途任务才算结束：最后一条任务可能刚被取走、
				// 仍在写入或失败统计，提前报 completed 会与真实结果不一致。
				if ds.QueueLen == 0 && ds.Processing == 0 {
					broadcastFn(terminalIndexStatus(total, ds.Failed-failuresBefore, limitReached, note))
					return
				}
				broadcastFn(IndexStatus{
					Total:     total,
					Processed: total - ds.QueueLen,
					Remaining: ds.QueueLen,
					Status:    "embedding",
				})
			}
		}()
	} else {
		// ds0.Processing == 0 保证所有失败都已计入 Failed（失败统计先于
		// in-flight 计数递减），可以直接判定终态。
		broadcastFn(terminalIndexStatus(total, ds0.Failed-failuresBefore, limitReached, note))
	}
	return nil
}

// terminalIndexStatus 构造索引终态：本轮有嵌入失败时如实报告 error，
// 而不是无论真实结果如何都写 completed（失败条目已降级 BM25，可重新索引重试）。
func terminalIndexStatus(total, failed int, truncated bool, note string) IndexStatus {
	st := IndexStatus{
		Total:     total,
		Processed: total,
		Status:    "completed",
		Truncated: truncated,
		Note:      note,
	}
	if failed > 0 {
		st.Status = "error"
		st.Error = fmt.Sprintf(
			"%d embedding task(s) failed; 失败条目已降级为 BM25，重新索引会重试嵌入",
			failed)
	}
	return st
}
