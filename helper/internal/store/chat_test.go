package store

import (
	"testing"
	"time"
)

// 聊天室的 SQL 涉及分页方向、公告回退与保留策略，这里覆盖完整链路。
func TestChatFlow(t *testing.T) {
	s := openTestStore(t)

	var ids []int64
	for i := 0; i < 5; i++ {
		m, err := s.AppendChat(ChatMessage{
			Kind: ChatText, UserID: 1, Username: "alice", DisplayName: "爱丽丝",
			Role: RoleOperator, Body: "消息" + string(rune('A'+i)),
			At: time.Now().Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("写入第 %d 条消息失败: %v", i, err)
		}
		if m.ID == 0 || m.RoleName != "普通用户" {
			t.Fatalf("返回的消息不完整: %+v", m)
		}
		ids = append(ids, m.ID)
	}

	// 最新一页：取最近 2 条，按时间正序返回
	page, err := s.ListChat(0, 2)
	if err != nil {
		t.Fatalf("读取最新消息失败: %v", err)
	}
	if len(page) != 2 || page[0].ID != ids[3] || page[1].ID != ids[4] {
		t.Fatalf("最新一页不符合预期: %+v", page)
	}

	// 向上翻页：比 ids[3] 更早的 2 条
	older, err := s.ListChat(ids[3], 2)
	if err != nil {
		t.Fatalf("向上翻页失败: %v", err)
	}
	if len(older) != 2 || older[0].ID != ids[1] || older[1].ID != ids[2] {
		t.Fatalf("翻页结果不符合预期: %+v", older)
	}

	// 重连补齐：比 ids[1] 更新的消息应是 ids[2..4]
	after, err := s.ListChatAfter(ids[1], 10)
	if err != nil {
		t.Fatalf("补齐消息失败: %v", err)
	}
	if len(after) != 3 || after[0].ID != ids[2] || after[2].ID != ids[4] {
		t.Fatalf("补齐结果不符合预期: %+v", after)
	}

	// 公告：最新一条可查，撤回后回退到上一条
	first, err := s.AppendChat(ChatMessage{
		Kind: ChatNotice, UserID: 2, Username: "admin", DisplayName: "管理员",
		Role: RoleAdmin, Body: "第一条公告",
	})
	if err != nil {
		t.Fatalf("写公告失败: %v", err)
	}
	second, err := s.AppendChat(ChatMessage{
		Kind: ChatNotice, UserID: 2, Username: "admin", DisplayName: "管理员",
		Role: RoleAdmin, Body: "第二条公告",
	})
	if err != nil {
		t.Fatalf("写公告失败: %v", err)
	}
	notice, err := s.LatestNotice()
	if err != nil || notice.ID != second.ID {
		t.Fatalf("最新公告应为 %d，实际 %+v（%v）", second.ID, notice, err)
	}
	if _, err := s.DeleteChat(second.ID); err != nil {
		t.Fatalf("撤回公告失败: %v", err)
	}
	notice, err = s.LatestNotice()
	if err != nil || notice.ID != first.ID {
		t.Fatalf("撤回后应回退到 %d，实际 %+v（%v）", first.ID, notice, err)
	}
	if _, err := s.DeleteChat(first.ID); err != nil {
		t.Fatalf("撤回公告失败: %v", err)
	}
	if _, err := s.LatestNotice(); err != ErrNotFound {
		t.Fatalf("公告清空后应返回 ErrNotFound，实际 %v", err)
	}

	// 保留策略：只留最新 2 条（此时共 5 条普通消息）
	n, err := s.PruneChat(2, 0)
	if err != nil {
		t.Fatalf("清理历史失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应清理 3 条，实际 %d", n)
	}
	rest, err := s.ListChat(0, 10)
	if err != nil {
		t.Fatalf("清理后读取失败: %v", err)
	}
	if len(rest) != 2 || rest[1].ID != ids[4] {
		t.Fatalf("清理后剩余消息不符合预期: %+v", rest)
	}

	// 删除后不可再按 ID 取到
	if _, err := s.DeleteChat(ids[4]); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if _, err := s.ChatByID(ids[4]); err != ErrNotFound {
		t.Fatalf("删除后应返回 ErrNotFound，实际 %v", err)
	}
}
