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
	n, files, err := s.PruneChat(2, 0)
	if err != nil {
		t.Fatalf("清理历史失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("应清理 3 条，实际 %d", n)
	}
	if len(files) != 0 {
		t.Fatalf("普通消息不应产生待清理文件，实际 %v", files)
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

// 文件消息：元数据能原样存取，清理历史时把文件 ID 交回调用方。
func TestChatFileMessage(t *testing.T) {
	s := openTestStore(t)

	const fid = "0123456789abcdef0123456789abcdef"
	m, err := s.AppendChat(ChatMessage{
		Kind: ChatFile, UserID: 3, Username: "bob", DisplayName: "鲍勃",
		Role: RoleAdmin, Body: "季度报表.xlsx", FileID: fid,
		FileName: "季度报表.xlsx", FileSize: 2048,
		FileMime: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	})
	if err != nil {
		t.Fatalf("写入文件消息失败: %v", err)
	}

	got, err := s.ChatFileByID(fid)
	if err != nil {
		t.Fatalf("按文件 ID 读取失败: %v", err)
	}
	if got.ID != m.ID || got.FileName != "季度报表.xlsx" || got.FileSize != 2048 ||
		got.FileMime != m.FileMime || got.Kind != ChatFile {
		t.Fatalf("文件消息元数据不一致: %+v", got)
	}

	if _, err := s.ChatFileByID("ffffffffffffffffffffffffffffffff"); err != ErrNotFound {
		t.Fatalf("不存在的文件 ID 应返回 ErrNotFound，实际 %v", err)
	}

	// 再发一条普通消息，让文件消息落到保留范围之外
	if _, err := s.AppendChat(ChatMessage{
		Kind: ChatText, UserID: 3, Username: "bob", Body: "后一条",
	}); err != nil {
		t.Fatalf("写入普通消息失败: %v", err)
	}
	n, files, err := s.PruneChat(1, 0)
	if err != nil || n != 1 {
		t.Fatalf("清理应删除 1 条，实际 %d（%v）", n, err)
	}
	if len(files) != 1 || files[0] != fid {
		t.Fatalf("清理应带回文件 ID %s，实际 %v", fid, files)
	}
	if _, err := s.ChatFileByID(fid); err != ErrNotFound {
		t.Fatalf("清理后文件消息应不存在，实际 %v", err)
	}
}
