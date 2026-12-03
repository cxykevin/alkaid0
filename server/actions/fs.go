package actions

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/cxykevin/alkaid0/internal/imagestore"
	"github.com/cxykevin/alkaid0/internal/sandboxutil"
	u "github.com/cxykevin/alkaid0/utils"
)

const (
	// fsRmTimeout 递归删除的超时上限。删除耗时与目录规模成正比，不能与单文件
	// 操作共用一个短超时：200ms 量级的上限只够删掉很小的目录，稍大的目录会
	// 删到一半就报超时，留下半删的树。
	fsRmTimeout        = 60 * time.Second
	maxFileContentSize = 1 << 20 // 1 MiB
)

// fsIOTimeout 单个文件系统操作（stat/read/write/mkdir/chmod…）的超时上限。
// 取 5s 而不是更短：Windows 上实时防护与冷缓存会让一次 MkdirAll/Stat 轻易超过
// 200ms，过短的超时会把"慢但正常"的操作误报成失败（Windows 实机在整机负载下
// 曾复现 FsMkdir 报 "filesystem operation timed out"）。
// 声明为变量仅为让回归测试能把它压到极小值（见 TestFsRm_NotLimitedBySingleIOTimeout）；
// 生产代码不应修改它。
var fsIOTimeout = 5 * time.Second

// ---- Timeout helpers ----

type fsOpResult[T any] struct {
	val T
	err error
}

// fsOpWithTimeout 在超时保护下执行返回值的文件系统操作。
// op 接收 ctx：长操作（大文件读取、递归删除）应在可中断处检查 ctx.Done()，
// 使超时后底层操作提前退出，而非继续运行到完成（避免 goroutine/fd 泄漏与"报错但磁盘被改"）。
func fsOpWithTimeout[T any](timeout time.Duration, op func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ch := make(chan fsOpResult[T], 1)
	go func() {
		// panic 兜底：op 中的 panic（如 make([]byte, 负数)）若不加 recover 会
		// 直接终止整个进程。转换为错误返回，调用方按普通失败处理。
		defer func() {
			if r := recover(); r != nil {
				var zero T
				ch <- fsOpResult[T]{val: zero, err: fmt.Errorf("filesystem operation panicked: %v", r)}
			}
		}()
		val, err := op(ctx)
		ch <- fsOpResult[T]{val: val, err: err}
	}()
	select {
	case res := <-ch:
		return res.val, res.err
	case <-ctx.Done():
		var zero T
		return zero, fmt.Errorf("filesystem operation timed out")
	}
}

// fsOpVoidWithTimeout 在超时保护下执行无返回值的文件系统操作
func fsOpVoidWithTimeout(timeout time.Duration, op func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ch := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- fmt.Errorf("filesystem operation panicked: %v", r)
			}
		}()
		ch <- op(ctx)
	}()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return fmt.Errorf("filesystem operation timed out")
	}
}

// ctxReader 在每次 Read 前检查 context，使阻塞读取可随取消提前返回
type ctxReader struct {
	r   io.Reader
	ctx context.Context
}

func (cr *ctxReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	return cr.r.Read(p)
}

// removeAllCtx 递归删除目录，在每层检查 ctx，超时/取消时提前退出。
// 相比 os.RemoveAll（无法中途取消），可避免"客户端已收到超时但后台仍在删改磁盘"。
func removeAllCtx(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// 先 Lstat（不跟随符号链接）：符号链接本身应被删除，而不是它指向的目标，
	// 与 os.RemoveAll 语义一致。否则 fs/rm 一个指向目录的链接会删掉目标目录里的内容。
	if li, lerr := os.Lstat(path); lerr != nil {
		return lerr
	} else if li.Mode()&os.ModeSymlink != 0 || !li.IsDir() {
		return os.Remove(path)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		// 不是目录（或不可读）：按文件/空目录删除
		return os.Remove(path)
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		child := filepath.Join(path, e.Name())
		if e.IsDir() {
			if err := removeAllCtx(ctx, child); err != nil {
				return err
			}
		} else if err := os.Remove(child); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

// ---- Path validation ----

// isBlockedPath 检查绝对路径是否被屏蔽访问
func isBlockedPath(path string) bool {
	cleaned := filepath.Clean(path)

	if runtime.GOOS == "windows" {
		// Windows 上大小写不敏感
		blockedUpper := strings.ToUpper(filepath.Clean(`C:\ProgramData`))
		cleanedUpper := strings.ToUpper(cleaned)
		if cleanedUpper == blockedUpper || strings.HasPrefix(cleanedUpper, blockedUpper+`\`) {
			return true
		}
		return false
	}

	// Unix/Linux: 屏蔽 /etc
	if cleaned == "/etc" || strings.HasPrefix(cleaned, "/etc/") {
		return true
	}
	return false
}

// validatePath 验证并解析路径
//   - cwd 非空时（有会话）：仅接受相对路径，验证防止路径穿越
//   - cwd 为空时（无会话）：仅接受绝对路径，检查屏蔽路径
func validatePath(cwd, relPath string) (string, error) {
	relPath = strings.ReplaceAll(relPath, "\\", "/")

	// 空路径
	if relPath == "" {
		if cwd == "" {
			return "", fmt.Errorf("path must not be empty")
		}
		return cwd, nil
	}

	if cwd == "" {
		// 无会话模式：仅接受绝对路径
		if !filepath.IsAbs(relPath) {
			return "", fmt.Errorf("absolute path is required when sessionId is not set")
		}
		fullPath := filepath.Clean(relPath)
		if isBlockedPath(fullPath) {
			return "", fmt.Errorf("access to %s is not allowed", fullPath)
		}
		return fullPath, nil
	}

	// 有会话模式：仅接受相对路径
	if relPath[0] == '/' {
		return "", fmt.Errorf("path must be relative")
	}

	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("path must be relative")
	}

	// 在 Clean 之前检查原始路径中的 . 和 .. 分量
	// ACP 协议使用 / 作为路径分隔符
	rawParts := strings.SplitSeq(relPath, "/")
	for part := range rawParts {
		if part == "." || part == ".." {
			return "", fmt.Errorf("path must not contain \".\" or \"..\"")
		}
	}

	cleaned := filepath.Clean(relPath)

	fullPath := filepath.Join(cwd, cleaned)

	// 确保仍在 cwd 内
	rel, err := filepath.Rel(cwd, fullPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("path escapes the working directory")
	}

	// 阻止访问 .alkaid0 目录。
	// 必须逐分量、大小写不敏感地判定：Windows/NTFS 大小写不敏感，".ALKAID0"、
	// ".Alkaid0" 会解析到同一个目录，此前的大小写敏感前缀比较可被绕过；
	// 逐分量还顺带覆盖嵌套路径（sub/.alkaid0/x），且不会像前缀比较那样误伤
	// ".alkaid0-backup" 这类合法名字。
	for part := range strings.SplitSeq(strings.ReplaceAll(rel, "\\", "/"), "/") {
		if strings.EqualFold(part, ".alkaid0") {
			return "", fmt.Errorf("access to .alkaid0 directory is not allowed")
		}
	}

	// 解析符号链接，防止工作区内的 symlink 把读写/删除操作引到工作区外
	if err := validateNoSymlinkEscape(cwd, fullPath); err != nil {
		return "", err
	}

	return fullPath, nil
}

// requirePath 拒绝空路径，供"创建/删除/改属性"类会改动文件系统的操作使用。
//
// validatePath 会把空路径映射为会话工作目录（供 stat/read 列出根目录，有测试依赖
// 该行为），但改动类操作绝不能接受空路径：fs/rm 传 "" 会递归删掉整个工作目录
// （含 .alkaid0 下的会话数据库），chmod/chown 传 "" 则会作用到工作目录根本身。
// 因此所有写入/删除/改属性入口都必须先经过本检查。
func requirePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return fmt.Errorf("path must not be empty")
	}
	return nil
}

// maxSymlinkDepth 符号链接解析深度上限，超过即拒绝（悬垂/循环链接）。
const maxSymlinkDepth = 40

// validateNoSymlinkEscape 对 fullPath 及其已存在的最长前缀解析符号链接，
// 确认解析后的真实路径仍在 cwd 内，防止工作区内的 symlink（如 node_modules、
// venv、用户手动链接的文件）把操作引到 /etc 或用户主目录等工作区外位置。
//
// 悬垂链接同样必须校验：filepath.EvalSymlinks 对"目标不存在"的链接返回错误，
// 旧实现遇到错误就向上跳过该分量，于是 cwd/link -> /outside/missing 会被判为
// 未逃逸；随后 fs/write 以 O_CREATE 跟随该链接，真的在 /outside 落盘。
func validateNoSymlinkEscape(cwd, fullPath string) error {
	return validateNoSymlinkEscapeDepth(cwd, fullPath, 0)
}

func validateNoSymlinkEscapeDepth(cwd, fullPath string, depth int) error {
	if depth > maxSymlinkDepth {
		return fmt.Errorf("too many levels of symbolic links")
	}
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		realCwd = filepath.Clean(cwd)
	}
	// 从 fullPath 向上逐级找已存在的前缀做解析检查
	checkPath := fullPath
	for {
		resolved, err := filepath.EvalSymlinks(checkPath)
		if err == nil {
			rel, relErr := filepath.Rel(realCwd, resolved)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("path escapes the working directory via symlink")
			}
			return nil
		}
		// EvalSymlinks 失败但该路径本身存在且是符号链接：说明它是悬垂链接
		// （或链接环）。内核在真正打开时仍会跟随它，必须显式解析其目标并校验。
		if li, lerr := os.Lstat(checkPath); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(checkPath)
			if rerr != nil {
				return fmt.Errorf("cannot resolve symlink %q: %v", checkPath, rerr)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(checkPath), target)
			}
			return validateNoSymlinkEscapeDepth(cwd, target, depth+1)
		}
		parent := filepath.Dir(checkPath)
		if parent == checkPath {
			return nil
		}
		checkPath = parent
	}
}

// ---- Request/Response types ----

// FsCommonRequest 通用的路径操作请求（stat, mkdir, rm）
type FsCommonRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
}

// FsStatResponse stat 响应
type FsStatResponse struct {
	Size        *int64 `json:"size,omitempty"`
	Permissions string `json:"permissions"`
	Owner       string `json:"owner"`
	Type        string `json:"type"` // "file" | "directory"
}

// FsReadRequest 读取文件/列出目录的请求
type FsReadRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Binary    bool   `json:"binary,omitempty"`
	Offset    int64  `json:"offset,omitempty"`
	Length    int64  `json:"length,omitempty"`
}

// FsReadResponse 读取文件/列出目录的响应
type FsReadResponse struct {
	Content any `json:"content"` // string | []FsDirEntry
}

// FsImageData fs/read 读取 @image/{id} 时返回的图片内容（base64，含元数据）。
type FsImageData struct {
	Type     string `json:"type"` // 固定 "image"
	MimeType string `json:"mimeType"`
	Data     string `json:"data"` // base64 编码的图片字节（模型看到的那一份）
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Size     int    `json:"size"`
	// ImageID 图片在会话内的虚拟路径 ID（@image/{id}），便于客户端回填引用。
	ImageID string `json:"alk.cxykevin.top/image_id"`
}

// FsDirEntry 目录条目
type FsDirEntry struct {
	Name string `json:"name"`
	Type string `json:"type"` // "file" | "directory"
	Size *int64 `json:"size,omitempty"`
}

// FsWriteRequest 写文件的请求
type FsWriteRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Content   string `json:"content"`
	Binary    bool   `json:"binary,omitempty"`
	Append    bool   `json:"append,omitempty"`
}

// FsWriteResponse 写文件的响应
type FsWriteResponse struct {
	BytesWritten int64 `json:"bytesWritten"`
}

// FsChmodRequest 更改权限的请求
type FsChmodRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Mode      string `json:"mode"`
}

// FsChownRequest 更改所有者的请求
type FsChownRequest struct {
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Owner     string `json:"owner"`
}

// ---- Handler functions ----

// FsStat 获取文件/文件夹信息
func FsStat(req FsCommonRequest, _ func(string, any, *string) error, _ uint64) (FsStatResponse, error) {
	if req.SessionID == "" {
		return FsStatResponse{}, fmt.Errorf("sessionId is required")
	}

	cwd, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return FsStatResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return FsStatResponse{}, err
	}

	info, err := fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) (fs.FileInfo, error) {
		return os.Stat(fullPath)
	})
	if err != nil {
		return FsStatResponse{}, err
	}

	fileType := "file"
	if info.IsDir() {
		fileType = "directory"
	}

	var size *int64
	if !info.IsDir() {
		s := info.Size()
		size = &s
	}

	owner, err := fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) (string, error) {
		return getOwner(info), nil
	})
	if err != nil {
		return FsStatResponse{}, err
	}

	return FsStatResponse{
		Size:        size,
		Permissions: getPermissions(info),
		Owner:       owner,
		Type:        fileType,
	}, nil
}

// FsRead 读取文件或列出目录。
// sessionId 可选：
//   - 设置 sessionId：仅接受相对路径，在会话工作目录内访问
//   - 不设置 sessionId：仅接受绝对路径，不能访问 /etc 或 C:\ProgramData
func FsRead(req FsReadRequest, _ func(string, any, *string) error, _ uint64) (FsReadResponse, error) {
	// 负数 offset/length 没有意义，且 offset 为负会让下游 fileSize-offset 溢出成
	// 负数，进而 make([]byte, 负数) panic（在 fsOpWithTimeout 的 goroutine 中会终止
	// 整个进程）；length 为负同样会直接进 make。这里显式拒绝。
	if req.Offset < 0 {
		return FsReadResponse{}, fmt.Errorf("offset must not be negative")
	}
	if req.Length < 0 {
		return FsReadResponse{}, fmt.Errorf("length must not be negative")
	}

	var cwd string
	if req.SessionID != "" {
		var err error
		cwd, _, err = sessionID2Cwd(req.SessionID)
		if err != nil {
			return FsReadResponse{}, fmt.Errorf("invalid sessionId: %v", err)
		}
	}

	// @image/{id}：图片虚拟路径，按会话工作区解析图片库条目并返回 base64 + 元数据。
	// 不经过 validatePath（那不是磁盘路径），但只允许在绑定会话的工作区内解析。
	if cwd != "" && imagestore.IsImagePath(req.Path) {
		im, err := imagestore.Resolve(cwd, req.Path)
		if err != nil {
			return FsReadResponse{}, err
		}
		return FsReadResponse{Content: FsImageData{
			Type:     "image",
			MimeType: im.MIME,
			Data:     base64.StdEncoding.EncodeToString(im.Data),
			Width:    im.Width,
			Height:   im.Height,
			Size:     im.Bytes,
			ImageID:  "@image/" + im.ID,
		}}, nil
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return FsReadResponse{}, err
	}

	info, err := fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) (fs.FileInfo, error) {
		return os.Stat(fullPath)
	})
	if err != nil {
		return FsReadResponse{}, err
	}

	// 目录：列出内容
	if info.IsDir() {
		entries, err := fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) ([]os.DirEntry, error) {
			return os.ReadDir(fullPath)
		})
		if err != nil {
			return FsReadResponse{}, err
		}

		dirList := make([]FsDirEntry, 0, len(entries))
		for _, entry := range entries {
			if entry.Name() == ".alkaid0" {
				continue
			}

			de := FsDirEntry{
				Name: entry.Name(),
				Type: "file",
			}
			if entry.IsDir() {
				de.Type = "directory"
			} else {
				finfo, err := entry.Info()
				if err == nil {
					s := finfo.Size()
					de.Size = &s
				}
			}
			dirList = append(dirList, de)
		}

		return FsReadResponse{Content: dirList}, nil
	}

	// 文件：读取内容
	var data []byte
	_, err = fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) (struct{}, error) {
		f, err := os.Open(fullPath)
		if err != nil {
			return struct{}{}, err
		}
		defer f.Close()

		// 获取文件大小用于边界检查
		info, err := f.Stat()
		if err != nil {
			return struct{}{}, err
		}
		fileSize := info.Size()

		// offset 超出文件大小时静默返回空内容
		if req.Offset >= fileSize {
			return struct{}{}, nil
		}

		if req.Offset > 0 {
			_, err = f.Seek(req.Offset, io.SeekStart)
			if err != nil {
				return struct{}{}, err
			}
		}

		if req.Length > 0 {
			// 确保读范围不超出文件结尾，超出时静默截断。
			// 入口已保证 req.Offset >= 0；这里仍对 maxRead 做下界防御，
			// 避免任何未来改动让负数进入 make([]byte, n)。
			maxRead := max(fileSize-req.Offset, 0)
			if req.Length > maxRead {
				req.Length = maxRead
			}
			if req.Length < 0 {
				req.Length = 0
			}
			data = make([]byte, req.Length)
			// ctx-aware 读取：每次 Read 前检查取消，超时提前退出
			n, err := io.ReadFull(&ctxReader{r: f, ctx: ctx}, data)
			if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
				return struct{}{}, err
			}
			data = data[:n]
		} else {
			// 未指定 length 时从 offset 读到文件结尾。
			// 限制最大读取量（对齐 maxFileContentSize），防止超大文件读入内存导致 OOM。
			limit := int64(maxFileContentSize) + 1
			data, err = io.ReadAll(&ctxReader{r: io.LimitReader(f, limit), ctx: ctx})
			if err != nil {
				return struct{}{}, err
			}
			if len(data) > maxFileContentSize {
				return struct{}{}, fmt.Errorf("file content exceeds %d bytes read limit", maxFileContentSize)
			}
		}
		return struct{}{}, nil
	})
	if err != nil {
		return FsReadResponse{}, err
	}

	var content any
	if req.Binary {
		content = base64.StdEncoding.EncodeToString(data)
	} else {
		content = string(data)
	}

	return FsReadResponse{Content: content}, nil
}

// FsWrite 写文件（不存在则创建，支持追加模式）
func FsWrite(req FsWriteRequest, _ func(string, any, *string) error, _ uint64) (FsWriteResponse, error) {
	if req.SessionID == "" {
		return FsWriteResponse{}, fmt.Errorf("sessionId is required")
	}
	if err := requirePath(req.Path); err != nil {
		return FsWriteResponse{}, err
	}

	cwd, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return FsWriteResponse{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return FsWriteResponse{}, err
	}

	// 解码内容
	var content []byte
	if req.Binary {
		content, err = base64.StdEncoding.DecodeString(req.Content)
		if err != nil {
			return FsWriteResponse{}, fmt.Errorf("invalid base64 content: %v", err)
		}
	} else {
		content = []byte(req.Content)
	}

	// 内容大小限制：不超过 1 MiB（binary 模式按解码后的原始二进制数据计大小）
	if len(content) > maxFileContentSize {
		return FsWriteResponse{}, fmt.Errorf(
			"content exceeds maximum size of 1MB (got %d bytes)", len(content))
	}

	// 确保父目录存在（新建目录的属主与终端任务的运行用户一致，见 sandbox.MkdirAllConfigured）
	parentDir := filepath.Dir(fullPath)
	err = fsOpVoidWithTimeout(fsIOTimeout, func(ctx context.Context) error {
		return sandboxutil.MkdirAll(parentDir, 0755)
	})
	if err != nil {
		return FsWriteResponse{}, fmt.Errorf("failed to create parent directory: %v", err)
	}

	// 写入文件
	var bytesWritten int64
	_, err = fsOpWithTimeout(fsIOTimeout, func(ctx context.Context) (struct{}, error) {
		// 超时后不再执行写盘，避免"已报超时但磁盘被改"的不一致
		if err := ctx.Err(); err != nil {
			return struct{}{}, err
		}
		if req.Append {
			// 追加模式无法用"临时文件 + rename"原子替换，保持原语义；
			// 但拒绝非普通文件：对 FIFO 以 O_WRONLY 打开会永久阻塞在 open，
			// 超时也无法取消（goroutine 泄漏）。
			if li, lerr := os.Stat(fullPath); lerr == nil && !li.Mode().IsRegular() {
				return struct{}{}, fmt.Errorf("refusing to append to non-regular file %s", fullPath)
			}
			f, err := os.OpenFile(fullPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				return struct{}{}, err
			}
			defer f.Close()
			n, err := f.Write(content)
			if err != nil {
				return struct{}{}, err
			}
			bytesWritten = int64(n)
			// 追加模式下文件可能刚被创建：属主与终端任务的运行用户保持一致
			sandboxutil.ApplyFileOwner(fullPath)
			return struct{}{}, nil
		}

		// 覆盖写：先写同目录临时文件，再 rename 原子替换。
		// 旧实现直接以 O_TRUNC 打开目标：一旦 200ms 超时（FUSE/网络盘/FIFO），
		// 调用方收到超时错误，后台却仍可能继续写入，且原内容已被截断，
		// 留下半截文件。临时文件方案保证目标要么保持原样、要么是完整新内容。
		target := fullPath
		if resolved, rerr := filepath.EvalSymlinks(fullPath); rerr == nil {
			// 目标已存在（可能是指向工作区内文件的符号链接）：写其真实路径，
			// 保持"写穿链接"的语义。
			target = resolved
		} else if li, lerr := os.Lstat(fullPath); lerr == nil && li.Mode()&os.ModeSymlink != 0 {
			// 悬垂链接（目标尚不存在）：解析链接目标，同样写穿。
			if link, lerr2 := os.Readlink(fullPath); lerr2 == nil {
				if !filepath.IsAbs(link) {
					link = filepath.Join(filepath.Dir(fullPath), link)
				}
				target = link
			}
		}

		tmp, err := os.CreateTemp(filepath.Dir(target), ".alkaid0-fswrite-*")
		if err != nil {
			return struct{}{}, err
		}
		tmpName := tmp.Name()
		cleanup := func() {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
		if err := tmp.Chmod(0644); err != nil {
			cleanup()
			return struct{}{}, err
		}
		// 分块写入并在每块前检查 ctx，使超时/取消能中断写入而不是继续改盘。
		for off := 0; off < len(content); {
			if err := ctx.Err(); err != nil {
				cleanup()
				return struct{}{}, err
			}
			n, werr := tmp.Write(content[off:])
			if werr != nil {
				cleanup()
				return struct{}{}, werr
			}
			off += n
			bytesWritten = int64(off)
		}
		if err := ctx.Err(); err != nil {
			cleanup()
			return struct{}{}, err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpName)
			return struct{}{}, err
		}
		// 文件的属主与终端任务的运行用户一致（配置 Agent.User / Agent.UserGroup）：
		// rename 前设好临时文件的属主，避免落盘后仍属于运行 agent 的账户。
		sandboxutil.ApplyFileOwner(tmpName)
		if err := os.Rename(tmpName, target); err != nil {
			_ = os.Remove(tmpName)
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	if err != nil {
		return FsWriteResponse{}, err
	}

	return FsWriteResponse{BytesWritten: bytesWritten}, nil
}

// FsMkdir 递归创建目录。
// sessionId 可选：
//   - 设置 sessionId：仅接受相对路径，在会话工作目录内创建
//   - 不设置 sessionId：仅接受绝对路径，不能创建屏蔽路径（Linux: /etc 及子路径、
//     Windows: C:\ProgramData 及子路径）下的目录
func FsMkdir(req FsCommonRequest, _ func(string, any, *string) error, _ uint64) (u.H, error) {
	if err := requirePath(req.Path); err != nil {
		return u.H{}, err
	}

	var cwd string
	if req.SessionID != "" {
		var err error
		cwd, _, err = sessionID2Cwd(req.SessionID)
		if err != nil {
			return u.H{}, fmt.Errorf("invalid sessionId: %v", err)
		}
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return u.H{}, err
	}

	err = fsOpVoidWithTimeout(fsIOTimeout, func(ctx context.Context) error {
		// 新建目录的属主与终端任务的运行用户一致（配置 Agent.User / Agent.UserGroup）
		return sandboxutil.MkdirAll(fullPath, 0755)
	})
	if err != nil {
		return u.H{}, err
	}

	return u.H{}, nil
}

// FsRm 递归删除文件或目录
func FsRm(req FsCommonRequest, _ func(string, any, *string) error, _ uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is required")
	}
	if err := requirePath(req.Path); err != nil {
		return u.H{}, err
	}

	cwd, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return u.H{}, err
	}

	// 双保险：即使路径解析出现意外，也绝不允许删除会话工作目录本身
	// （否则会连同 .alkaid0 下的会话数据库一起删掉）。
	if filepath.Clean(fullPath) == filepath.Clean(cwd) {
		return u.H{}, fmt.Errorf("refusing to delete the session working directory")
	}

	err = fsOpVoidWithTimeout(fsRmTimeout, func(ctx context.Context) error {
		// 可中断的递归删除：超时后提前退出，避免后台继续删改磁盘
		return removeAllCtx(ctx, fullPath)
	})
	if err != nil {
		return u.H{}, err
	}

	return u.H{}, nil
}

// FsChmod 更改文件权限
func FsChmod(req FsChmodRequest, _ func(string, any, *string) error, _ uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is required")
	}
	if req.Mode == "" {
		return u.H{}, fmt.Errorf("mode is required")
	}
	if err := requirePath(req.Path); err != nil {
		return u.H{}, err
	}

	cwd, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return u.H{}, err
	}

	modeVal, err := strconv.ParseUint(req.Mode, 8, 32)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid mode: %v", err)
	}

	if runtime.GOOS == "windows" {
		err = fsOpVoidWithTimeout(fsIOTimeout, func(ctx context.Context) error {
			if modeVal&0200 == 0 {
				// 禁止所有者写 → 设为只读
				return os.Chmod(fullPath, 0444)
			}
			return os.Chmod(fullPath, 0666)
		})
	} else {
		err = fsOpVoidWithTimeout(fsIOTimeout, func(ctx context.Context) error {
			return os.Chmod(fullPath, os.FileMode(modeVal))
		})
	}
	if err != nil {
		return u.H{}, err
	}

	return u.H{}, nil
}

// FsChown 更改文件所有者
func FsChown(req FsChownRequest, _ func(string, any, *string) error, _ uint64) (u.H, error) {
	if req.SessionID == "" {
		return u.H{}, fmt.Errorf("sessionId is required")
	}
	if req.Owner == "" {
		return u.H{}, fmt.Errorf("owner is required")
	}
	if err := requirePath(req.Path); err != nil {
		return u.H{}, err
	}

	cwd, _, err := sessionID2Cwd(req.SessionID)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid sessionId: %v", err)
	}

	fullPath, err := validatePath(cwd, req.Path)
	if err != nil {
		return u.H{}, err
	}

	usr, err := user.Lookup(req.Owner)
	if err != nil {
		return u.H{}, fmt.Errorf("failed to look up user: %v", err)
	}

	uid, err := strconv.Atoi(usr.Uid)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid uid: %v", err)
	}

	gid, err := strconv.Atoi(usr.Gid)
	if err != nil {
		return u.H{}, fmt.Errorf("invalid gid: %v", err)
	}

	err = fsOpVoidWithTimeout(fsIOTimeout, func(ctx context.Context) error {
		return os.Chown(fullPath, uid, gid)
	})
	if err != nil {
		return u.H{}, err
	}

	return u.H{}, nil
}
