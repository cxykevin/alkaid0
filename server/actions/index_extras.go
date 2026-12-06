package actions

import (
	"fmt"

	"github.com/cxykevin/alkaid0/context/codebase"
	"github.com/cxykevin/alkaid0/storage/structs"
)

// indexTempfs 在索引重建后，重新索引 temp 文件。
// 会话历史走独立的 codebase_history 表（见 historyindex.go），不再拼成
// chathistory/{id} 整会话条目塞进代码索引。
func indexTempfs(cwd string) {
	db, err := loadDB(cwd)
	if err != nil {
		logger.Warn("index extras: load db failed: %v", err)
		return
	}
	defer closeDB(cwd)

	// 最新的 60 条 ReferFiles（temp 文件）
	var refs []structs.ReferFiles
	if err := db.Order("chat_id DESC").Limit(60).Find(&refs).Error; err != nil {
		logger.Warn("index extras: query refer files failed: %v", err)
		return
	}
	for i := range refs {
		content := refs[i].Content
		filePath := fmt.Sprintf("tempfs/%d/%s", refs[i].ChatID, refs[i].Path)
		if same, _ := codebase.CheckContentHash(cwd, filePath, "", content); !same {
			_ = codebase.AddToQueue(cwd, codebase.EmbedTask{
				FilePath:    filePath,
				FullContent: content,
				EmbedText:   content,
				Tags:        []string{"tempfs"},
			})
		}
	}
	logger.Info("index extras: queued %d tempfs files", len(refs))
}
