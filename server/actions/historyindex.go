package actions

import (
	"fmt"
	"strings"
	"time"

	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/storage/structs"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// 会话历史索引
//
// 一条记录 = 一轮：用户消息 + 该轮最后一条 assistant 正文。工具调用前后的
// 中间 assistant 消息、思考内容（ThinkingDelta）与工具结果一概不取。
// ---------------------------------------------------------------------------

// historyTurnContent 组装一轮的索引文本。
func historyTurnContent(user, agent string) string {
	return "[User]\n" + strings.TrimSpace(user) + "\n\n[Assistant]\n" + strings.TrimSpace(agent)
}

// collectHistoryTurns 从会话活跃分支抽取轮次（正序）。limit > 0 时只保留最近 N 轮。
func collectHistoryTurns(db *gorm.DB, chatID uint32, limit int) ([]codebase.HistoryTurn, error) {
	if db == nil || chatID == 0 {
		return nil, nil
	}

	var messages []structs.Messages
	if err := structs.OnActiveBranch(db, chatID).
		Where("type IN (?, ?)", structs.MessagesRoleUser, structs.MessagesRoleAgent).
		Order("id ASC").
		Find(&messages).Error; err != nil {
		return nil, err
	}

	turns := make([]codebase.HistoryTurn, 0, len(messages)/2)
	var (
		current   *codebase.HistoryTurn
		userText  string
		agentText string
	)
	flush := func() {
		if current == nil || current.AgentMsgID == 0 || strings.TrimSpace(agentText) == "" {
			return
		}
		turn := *current
		turn.Content = historyTurnContent(userText, agentText)
		turns = append(turns, turn)
	}

	for _, msg := range messages {
		switch msg.Type {
		case structs.MessagesRoleUser:
			flush()
			current = &codebase.HistoryTurn{ChatID: chatID, UserMsgID: msg.ID, CreatedAt: int64(msg.Time)}
			userText = msg.Delta
			agentText = ""
		case structs.MessagesRoleAgent:
			// 同一轮可能有多条 assistant（工具调用前后）：只保留最后一条带正文的。
			if current != nil && strings.TrimSpace(msg.Delta) != "" {
				current.AgentMsgID = msg.ID
				agentText = msg.Delta
			}
		}
	}
	flush()

	if limit > 0 && len(turns) > limit {
		turns = turns[len(turns)-limit:]
	}
	return turns, nil
}

// indexLastHistoryTurn 只索引当前会话的最后一轮（回合结束时调用）。
// 工具调用轮结束时若最后一条 assistant 还不是最终回复，会在后续回合再次覆盖写入。
func indexLastHistoryTurn(session *structs.Chats, cwd string) {
	if session == nil || session.DB == nil {
		return
	}

	var user structs.Messages
	if err := structs.OnActiveBranch(session.DB, session.ID).
		Where("type = ?", structs.MessagesRoleUser).
		Order("id DESC").Limit(1).Find(&user).Error; err != nil || user.ID == 0 {
		return
	}

	var agent structs.Messages
	if err := structs.OnActiveBranch(session.DB, session.ID).
		Where("type = ? AND id > ?", structs.MessagesRoleAgent, user.ID).
		Order("id DESC").Limit(1).Find(&agent).Error; err != nil || agent.ID == 0 {
		return
	}
	if strings.TrimSpace(agent.Delta) == "" {
		return
	}

	turn := codebase.HistoryTurn{
		ChatID:     session.ID,
		UserMsgID:  user.ID,
		AgentMsgID: agent.ID,
		Content:    historyTurnContent(user.Delta, agent.Delta),
		CreatedAt:  int64(user.Time),
	}
	if _, err := codebase.IndexHistoryTurn(cwd, turn); err != nil {
		logger.Warn("index session %d history turn %d: %v", session.ID, user.ID, err)
	}
}

// indexSessionHistory 同步索引一个会话的全部历史轮次（供冷加载的后台 goroutine 使用；
// 调用方本身已在后台运行，无需再起 goroutine）。
func indexSessionHistory(session *structs.Chats, cwd string) {
	if session == nil || session.DB == nil {
		return
	}
	turns, err := collectHistoryTurns(session.DB, session.ID, 0)
	if err != nil {
		logger.Warn("index session %d history: query messages failed: %v", session.ID, err)
		return
	}
	if len(turns) == 0 {
		return
	}
	if _, err := codebase.IndexHistoryTurns(cwd, turns, nil); err != nil {
		logger.Warn("index session %d history: %v", session.ID, err)
	}
}

// indexChatHistoryIncremental 索引一个会话的全部历史轮次（已索引的由 hash 跳过），
// 返回等待后台 goroutine 收尾的 join 函数。
//
// 调用方（关闭会话 / 延迟释放）必须在返回前 join：后台任务会重新打开该目录的
// 索引库，若此时目录资源已清理，就会出现「释放后仍在写索引库」的竞态。
func indexChatHistoryIncremental(session *structs.Chats, cwd string) func(timeout time.Duration) bool {
	skip := func(time.Duration) bool { return true }
	if session == nil || session.DB == nil {
		return skip
	}

	turns, err := collectHistoryTurns(session.DB, session.ID, 0)
	if err != nil {
		logger.Warn("index chat history: query messages failed: %v", err)
		return skip
	}
	if len(turns) == 0 {
		return skip
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := codebase.IndexHistoryTurns(cwd, turns, nil); err != nil {
			logger.Warn("index chat history session %d: %v", session.ID, err)
		}
	}()
	return func(timeout time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(timeout):
			return false
		}
	}
}

// indexAllHistory 在当前工作目录的全部会话上执行历史索引（后台调用）。
// limit > 0 时每个会话只处理最近 N 轮。
func indexAllHistory(cwd string, limit int, broadcastFn func(codebase.IndexStatus)) {
	db, err := loadDB(cwd)
	if err != nil {
		if broadcastFn != nil {
			broadcastFn(codebase.IndexStatus{Status: "error", Error: fmt.Sprintf("load db: %v", err)})
		}
		return
	}
	defer closeDB(cwd)

	var chats []structs.Chats
	if err := db.Order("id ASC").Find(&chats).Error; err != nil {
		if broadcastFn != nil {
			broadcastFn(codebase.IndexStatus{Status: "error", Error: fmt.Sprintf("query sessions: %v", err)})
		}
		return
	}

	total := len(chats)
	for i := range chats {
		turns, err := collectHistoryTurns(db, chats[i].ID, limit)
		if err != nil {
			logger.Warn("collect history for session %d: %v", chats[i].ID, err)
			continue
		}
		if len(turns) > 0 {
			if _, err := codebase.IndexHistoryTurns(cwd, turns, nil); err != nil {
				logger.Warn("index history for session %d: %v", chats[i].ID, err)
			}
		}
		if broadcastFn != nil {
			broadcastFn(codebase.IndexStatus{
				Status:      "indexing",
				Total:       total,
				Processed:   i + 1,
				Remaining:   total - i - 1,
				CurrentFile: fmt.Sprintf("session %d (%d turns)", chats[i].ID, len(turns)),
			})
		}
	}
}
