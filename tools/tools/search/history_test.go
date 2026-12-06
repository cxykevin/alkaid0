package search

import (
	"context"
	"strings"
	"testing"

	"github.com/cxykevin/alkaid0/storage/structs"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupHistoryDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := db.AutoMigrate(&structs.Chats{}, &structs.Messages{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func seedChat(t *testing.T, db *gorm.DB, id uint32, title, aiTitle string) {
	t.Helper()
	if err := db.Create(&structs.Chats{ID: id, Title: title, AITitle: aiTitle}).Error; err != nil {
		t.Fatalf("create chat %d: %v", id, err)
	}
}

func TestSearchHistoryMeta(t *testing.T) {
	db := setupHistoryDB(t)

	seedChat(t, db, 100, "cronjob design", "")
	seedChat(t, db, 101, "", "API 讨论")
	seedChat(t, db, 102, "current session", "")

	// 标题命中（默认排除当前会话）
	hits, err := searchHistoryMeta(db, "cronjob", 0, 102)
	if err != nil {
		t.Fatalf("searchHistoryMeta: %v", err)
	}
	if len(hits) != 1 || hits[0].ChatID != 100 || hits[0].MatchedBy != "title" {
		t.Fatalf("应只命中会话 100 的标题（当前会话 102 必须排除）: %+v", hits)
	}

	// AI 标题命中
	hits, err = searchHistoryMeta(db, "API", 0, 102)
	if err != nil {
		t.Fatalf("searchHistoryMeta: %v", err)
	}
	if len(hits) != 1 || hits[0].ChatID != 101 || hits[0].MatchedBy != "title" {
		t.Fatalf("应命中会话 101 的 AI 标题: %+v", hits)
	}

	// 纯数字 session id
	hits, err = searchHistoryMeta(db, "101", 0, 102)
	if err != nil {
		t.Fatalf("searchHistoryMeta: %v", err)
	}
	if len(hits) != 1 || hits[0].ChatID != 101 || hits[0].MatchedBy != "session id" {
		t.Fatalf("数字 query 应命中 session id: %+v", hits)
	}

	// scope 限定
	hits, err = searchHistoryMeta(db, "design", 100, 102)
	if err != nil {
		t.Fatalf("searchHistoryMeta: %v", err)
	}
	if len(hits) != 1 || hits[0].ChatID != 100 {
		t.Fatalf("path=@history/100 只能命中会话 100: %+v", hits)
	}
}

func TestSearchHistoryMetaLIKEWildcardsAreLiteral(t *testing.T) {
	db := setupHistoryDB(t)
	seedChat(t, db, 100, "100% done", "")
	seedChat(t, db, 101, "plain text", "")

	hits, err := searchHistoryMeta(db, "100%", 0, 102)
	if err != nil {
		t.Fatalf("searchHistoryMeta: %v", err)
	}
	if len(hits) != 1 || hits[0].ChatID != 100 {
		t.Fatalf("%% 必须按字面匹配: %+v", hits)
	}
}

func TestHistoryDedupSortAndLimit(t *testing.T) {
	hits := []historyHit{
		{ChatID: 1, UserMsgID: 10, CreatedAt: 100, MatchedBy: "content", Text: "older"},
		{ChatID: 1, UserMsgID: 10, CreatedAt: 100, MatchedBy: "content", Text: "dup"},
		{ChatID: 2, UserMsgID: 20, CreatedAt: 200, MatchedBy: "content", Text: "newer"},
		{ChatID: 1, CreatedAt: 50, MatchedBy: "title", Text: "title dup covered"},
		{ChatID: 3, UserMsgID: 30, CreatedAt: 300, MatchedBy: "content", Text: "newest"},
		{ChatID: 4, UserMsgID: 40, CreatedAt: 400, MatchedBy: "content", Text: "too many"},
	}
	deduped := dedupHistoryHits(hits)
	if len(deduped) != 4 {
		t.Fatalf("去重后应剩 4 条（会话 1 的标题命中被内容命中覆盖）: %+v", deduped)
	}

	// 模拟 runHistorySearch 的排序与截断：时间倒序，最多 3 条。
	sortHistoryHits(deduped)
	if len(deduped) > historyMaxResults {
		deduped = deduped[:historyMaxResults]
	}
	if len(deduped) != 3 {
		t.Fatalf("应只保留 3 条，got %d", len(deduped))
	}
	if deduped[0].UserMsgID != 40 || deduped[1].UserMsgID != 30 || deduped[2].UserMsgID != 20 {
		t.Fatalf("应按时间倒序（最新在前）: %+v", deduped)
	}
}

func TestSearchTypeParameter(t *testing.T) {
	if _, ok := paras["type"]; !ok {
		t.Fatal("type 参数未注册")
	}
	if _, ok := paras["online"]; ok {
		t.Fatal("online 参数应已被 type 取代")
	}
	mk := func(v any) map[string]*any { return map[string]*any{"type": &v} }
	if mode, err := getSearchType(mk(" Local ")); err != nil || mode != searchModeLocal {
		t.Fatalf("local 应被接受并归一化: mode=%q err=%v", mode, err)
	}
	if mode, err := getSearchType(mk("history")); err != nil || mode != searchModeHistory {
		t.Fatalf("history 应被接受: mode=%q err=%v", mode, err)
	}
	if _, err := getSearchType(mk("web")); err == nil {
		t.Fatal("未知 type 必须报错")
	}
	if _, err := getSearchType(map[string]*any{}); err == nil {
		t.Fatal("缺少 type 必须报错")
	}
}

func TestRunHistorySearchUsesIndexAndCapsThree(t *testing.T) {
	db := setupHistoryDB(t)
	for id := uint32(100); id <= 104; id++ {
		seedChat(t, db, id, "", "")
	}

	prev := historySearchFn
	historySearchFn = func(ctx context.Context, directory, query string, limit int, scopeChatID, excludeChatID uint32) ([]HistorySearchResult, error) {
		if limit != historyMaxResults {
			t.Fatalf("limit 应为 %d，got %d", historyMaxResults, limit)
		}
		if excludeChatID != 102 {
			t.Fatalf("应排除当前会话 102，got %d", excludeChatID)
		}
		return []HistorySearchResult{
			{ChatID: 100, UserMsgID: 1, Content: "[User]\ncronjob one\n\n[Assistant]\ndone", CreatedAt: 100},
			{ChatID: 100, UserMsgID: 1, Content: "[User]\ncronjob one\n\n[Assistant]\ndone", CreatedAt: 100}, // 重复
			{ChatID: 101, UserMsgID: 2, Content: "[User]\ncronjob two\n\n[Assistant]\ndone", CreatedAt: 200},
			{ChatID: 103, UserMsgID: 3, Content: "[User]\ncronjob three\n\n[Assistant]\ndone", CreatedAt: 300},
			{ChatID: 104, UserMsgID: 4, Content: "[User]\ncronjob four\n\n[Assistant]\ndone", CreatedAt: 400},
		}, nil
	}
	defer func() { historySearchFn = prev }()

	session := &structs.Chats{ID: 102, DB: db}
	query := any("cronjob")
	typ := any("history")
	mp := map[string]*any{"query": &query, "type": &typ}

	_, _, result, err := runHistorySearch(session, mp, nil, "cronjob")
	if err != nil {
		t.Fatalf("runHistorySearch: %v", err)
	}
	if success, ok := (*result["success"]).(bool); !ok || !success {
		t.Fatal("runHistorySearch 应成功")
	}
	out, _ := (*result["output"]).(string)
	if got := strings.Count(out, "[history "); got != 3 {
		t.Fatalf("历史结果必须只保留 3 条，got %d:\n%s", got, out)
	}
	// 时间倒序：104 → 103 → 101（100 被 104/103/101 挤出）
	if !strings.Contains(out, "session 104") || !strings.Contains(out, "session 103") || !strings.Contains(out, "session 101") {
		t.Errorf("应按时间倒序保留最新的 3 条: %s", out)
	}
	if strings.Contains(out, "session 100") {
		t.Errorf("最旧的一条不应出现: %s", out)
	}
	if !strings.Contains(out, "Use read with path") {
		t.Errorf("输出应提示用 read 读取历史会话: %s", out)
	}
}
