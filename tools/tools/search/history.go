package search

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cxykevin/alkaid0/storage/structs"
	"gorm.io/gorm"
)

// 搜索模式（search 工具的 type 参数）。
const (
	searchModeLocal   = "local"
	searchModeOnline  = "online"
	searchModeHistory = "history"
)

// getSearchType 读取并校验 type 参数。
func getSearchType(mp map[string]*any) (string, error) {
	v, err := getStringParam(mp, "type")
	if err != nil {
		return "", err
	}
	mode := strings.ToLower(strings.TrimSpace(v))
	switch mode {
	case searchModeLocal, searchModeOnline, searchModeHistory:
		return mode, nil
	}
	return "", fmt.Errorf("invalid type %q: must be %s, %s or %s", v, searchModeLocal, searchModeOnline, searchModeHistory)
}

const (
	historySnippetRadius   = 80  // 命中位置两侧保留的字节数
	historySnippetMaxRunes = 240 // 无命中位置时截取的最大字符数
	// historyMaxResults 历史检索的硬上限（用户要求：历史仅展示 3 条）。
	historyMaxResults = 3
)

// HistorySearchResult 一条历史命中（由 codebase 历史表检索）。
type HistorySearchResult struct {
	ChatID     uint32
	UserMsgID  uint64
	AgentMsgID uint64
	Content    string
	Score      float64
	CreatedAt  int64
}

// HistorySearchFn 历史检索函数类型。
type HistorySearchFn func(ctx context.Context, directory, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistorySearchResult, error)

var historySearchFn HistorySearchFn

// SetHistorySearchFn 注入历史检索实现（ui/startup 调用，避免 tools → codebase 依赖）。
func SetHistorySearchFn(fn HistorySearchFn) {
	historySearchFn = fn
}

// historyHit 统一后的历史结果（内容命中与标题/session id 命中）。
type historyHit struct {
	ChatID    uint32
	UserMsgID uint64
	CreatedAt int64
	Title     string
	Text      string
	MatchedBy string // content | title | session id
}

// runHistorySearch 执行 history 模式搜索：
//   - 内容命中走独立的历史向量/BM25 索引（一轮一条）；
//   - 标题与纯数字 session id 仍直接查会话表；
//   - path=@history/{session_id} 时只在该会话内检索；默认排除当前会话；
//   - 去重后按时间倒序，最多 3 条。
func runHistorySearch(session *structs.Chats, mp map[string]*any, cross []*any, query string) (bool, []*any, map[string]*any, error) {
	if session == nil || session.DB == nil {
		return errResult("session database is not available", cross)
	}
	if strings.TrimSpace(query) == "" {
		return errResult("empty query", cross)
	}

	var scopeID uint32
	if searchPath, _ := getStringParamDefault(mp, "path", ""); searchPath != "" {
		id, ok := structs.ParseHistoryPath(searchPath)
		if !ok {
			return errResult("in history mode, path must be @history/{session_id}", cross)
		}
		scopeID = id
	}

	ctx := session.GetContext()
	if ctx == nil {
		ctx = context.Background()
	}

	root := session.Root
	if root == "" {
		root = "."
	}

	var hits []historyHit
	if historySearchFn != nil {
		results, err := historySearchFn(ctx, root, query, historyMaxResults, scopeID, session.ID)
		if err != nil {
			return errResult("history search failed: "+err.Error(), cross)
		}
		for _, r := range results {
			hits = append(hits, historyHit{
				ChatID:    r.ChatID,
				UserMsgID: r.UserMsgID,
				CreatedAt: r.CreatedAt,
				Text:      r.Content,
				MatchedBy: "content",
			})
		}
	} else {
		logger.Debug("history search not available (not initialized)")
	}

	meta, err := searchHistoryMeta(session.DB, query, scopeID, session.ID)
	if err != nil {
		return errResult("history meta search failed: "+err.Error(), cross)
	}
	hits = append(hits, meta...)

	hits = dedupHistoryHits(hits)
	attachHistoryTitles(session.DB, hits)

	sortHistoryHits(hits)
	if len(hits) > historyMaxResults {
		hits = hits[:historyMaxResults]
	}

	outAny := any(formatHistoryHits(hits, query, scopeID))
	successAny := any(true)
	return false, cross, map[string]*any{
		"success": &successAny,
		"output":  &outAny,
	}, nil
}

// sortHistoryHits 按时间倒序（最新在前）；同时间按 user 消息 id 倒序。
func sortHistoryHits(hits []historyHit) {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].CreatedAt != hits[j].CreatedAt {
			return hits[i].CreatedAt > hits[j].CreatedAt
		}
		return hits[i].UserMsgID > hits[j].UserMsgID
	})
}

// dedupHistoryHits 去重：内容命中按 (会话, user 消息) 唯一；标题/session id 命中
// 若已被内容命中覆盖则丢弃。
func dedupHistoryHits(hits []historyHit) []historyHit {
	seenContent := make(map[[2]uint64]struct{}, len(hits))
	seenChat := make(map[uint32]struct{}, len(hits))
	out := make([]historyHit, 0, len(hits))
	for _, h := range hits {
		if h.MatchedBy == "content" {
			key := [2]uint64{uint64(h.ChatID), h.UserMsgID}
			if _, ok := seenContent[key]; ok {
				continue
			}
			seenContent[key] = struct{}{}
			seenChat[h.ChatID] = struct{}{}
			out = append(out, h)
			continue
		}
		if _, ok := seenChat[h.ChatID]; ok {
			continue
		}
		seenChat[h.ChatID] = struct{}{}
		out = append(out, h)
	}
	return out
}

// attachHistoryTitles 为命中的会话补标题（一次查询）。
func attachHistoryTitles(db *gorm.DB, hits []historyHit) {
	if len(hits) == 0 {
		return
	}
	ids := make([]uint32, 0, len(hits))
	seen := make(map[uint32]struct{}, len(hits))
	for _, h := range hits {
		if _, ok := seen[h.ChatID]; ok {
			continue
		}
		seen[h.ChatID] = struct{}{}
		ids = append(ids, h.ChatID)
	}
	var chats []structs.Chats
	if err := db.Select("id", "title", "ai_title").Where("id IN ?", ids).Find(&chats).Error; err != nil {
		return
	}
	titles := make(map[uint32]string, len(chats))
	for i := range chats {
		titles[chats[i].ID] = historyChatTitle(&chats[i])
	}
	for i := range hits {
		hits[i].Title = titles[hits[i].ChatID]
	}
}

// searchHistoryMeta 只匹配标题与纯数字 session id（不扫消息内容）。
func searchHistoryMeta(db *gorm.DB, query string, scopeID, currentID uint32) ([]historyHit, error) {
	raw := strings.TrimSpace(query)
	like := "%" + escapeLikePattern(raw) + "%"

	var hits []historyHit
	tq := db.Select("id", "title", "ai_title", "updated_at").
		Where("title LIKE ? ESCAPE '\\' OR ai_title LIKE ? ESCAPE '\\'", like, like)
	if scopeID != 0 {
		tq = tq.Where("id = ?", scopeID)
	} else {
		tq = tq.Where("id <> ?", currentID)
	}
	var titleRows []structs.Chats
	if err := tq.Order("updated_at DESC").Limit(historyMaxResults).Find(&titleRows).Error; err != nil {
		return nil, err
	}
	for i := range titleRows {
		hits = append(hits, historyHit{
			ChatID:    titleRows[i].ID,
			CreatedAt: titleRows[i].UpdatedAt.Unix(),
			Title:     historyChatTitle(&titleRows[i]),
			Text:      historyChatTitle(&titleRows[i]),
			MatchedBy: "title",
		})
	}

	if id, ok := parseSessionID(raw); ok && (scopeID == 0 || scopeID == id) && (scopeID != 0 || id != currentID) {
		var chat structs.Chats
		if err := db.Select("id", "title", "ai_title", "updated_at").First(&chat, id).Error; err == nil {
			hits = append(hits, historyHit{
				ChatID:    chat.ID,
				CreatedAt: chat.UpdatedAt.Unix(),
				Title:     historyChatTitle(&chat),
				Text:      historyChatTitle(&chat),
				MatchedBy: "session id",
			})
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	}
	return hits, nil
}

func historyChatTitle(chat *structs.Chats) string {
	if t := strings.TrimSpace(chat.Title); t != "" {
		return t
	}
	return strings.TrimSpace(chat.AITitle)
}

func parseSessionID(s string) (uint32, bool) {
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil || id == 0 {
		return 0, false
	}
	return uint32(id), true
}

var likeEscaper = strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_")

// escapeLikePattern 转义 SQL LIKE 的通配符，让用户输入按字面匹配。
func escapeLikePattern(s string) string {
	return likeEscaper.Replace(s)
}

// historySnippetText 把命中位置附近的文本压成一行摘要。
func historySnippetText(text, query string) string {
	flat := strings.Join(strings.Fields(text), " ")
	lowerFlat := strings.ToLower(flat)
	idx := strings.Index(lowerFlat, strings.ToLower(query))
	if idx < 0 {
		return truncateRunes(flat, historySnippetMaxRunes)
	}
	start := max(idx-historySnippetRadius, 0)
	end := min(idx+len(query)+historySnippetRadius, len(flat))
	// 对齐到 UTF-8 字符边界
	for start > 0 && start < len(flat) && !utf8.RuneStart(flat[start]) {
		start--
	}
	for end > 0 && end < len(flat) && !utf8.RuneStart(flat[end]) {
		end--
	}
	out := flat[start:end]
	if start > 0 {
		out = "..." + out
	}
	if end < len(flat) {
		out += "..."
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

// formatHistoryHits 格式化 history 模式结果。
func formatHistoryHits(hits []historyHit, query string, scopeID uint32) string {
	if len(hits) == 0 {
		if scopeID != 0 {
			return fmt.Sprintf("No history matches found in session %d.", scopeID)
		}
		return "No history matches found."
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Found %d history match(es):\n\n", len(hits))
	for _, h := range hits {
		title := h.Title
		if title == "" {
			title = "(untitled)"
		}
		stamp := ""
		if h.CreatedAt > 0 {
			stamp = time.Unix(h.CreatedAt, 0).Local().Format("2006-01-02 15:04")
		}
		if stamp != "" {
			fmt.Fprintf(&b, "[history %s] session %d (%s)\n", stamp, h.ChatID, title)
		} else {
			fmt.Fprintf(&b, "[history] session %d (%s)\n", h.ChatID, title)
		}
		fmt.Fprintf(&b, "  matched: %s\n", h.MatchedBy)
		if h.MatchedBy == "content" {
			fmt.Fprintf(&b, "  %s\n", historySnippetText(h.Text, query))
		} else {
			fmt.Fprintf(&b, "  %s\n", h.Text)
		}
		b.WriteString("\n")
	}
	b.WriteString("---\n")
	b.WriteString("Use read with path \"@history/<session_id>\" to load that session's last 16 user/assistant messages.\n")
	return b.String()
}
