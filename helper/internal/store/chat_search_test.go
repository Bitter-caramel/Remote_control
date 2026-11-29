package store

import (
	"testing"
)

// 搜索：只返回包含关键字的最近消息，时间正序，且 % 按普通字符处理。
func TestSearchChat(t *testing.T) {
	s := openTestStore(t)

	bodies := []string{
		"数据库连接失败，正在重试",
		"巡检完成，全部正常",
		"重试次数 100%",
	}
	for i, b := range bodies {
		if _, err := s.AppendChat(ChatMessage{
			Kind: ChatText, UserID: 1, Username: "u", DisplayName: "运维", Role: 3, Body: b,
		}); err != nil {
			t.Fatalf("写入第 %d 条消息失败: %v", i, err)
		}
	}

	got, err := s.SearchChat("重试", 10)
	if err != nil {
		t.Fatalf("搜索失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应匹配 2 条，实际 %d 条: %+v", len(got), got)
	}
	if got[0].Body != "数据库连接失败，正在重试" || got[1].Body != "重试次数 100%" {
		t.Fatalf("结果应按时间正序返回，实际顺序: %q, %q", got[0].Body, got[1].Body)
	}

	// 通配符按字面量处理：只有真的包含 "%" 的那条能命中
	if list, err := s.SearchChat("%", 10); err != nil {
		t.Fatalf("搜索 %% 失败: %v", err)
	} else if len(list) != 1 || list[0].Body != "重试次数 100%" {
		t.Fatalf("%% 应按普通字符匹配，实际: %+v", list)
	}

	if list, err := s.SearchChat("不存在的关键字", 10); err != nil {
		t.Fatalf("搜索失败: %v", err)
	} else if len(list) != 0 {
		t.Fatalf("不应有匹配，实际 %d 条", len(list))
	}
}
