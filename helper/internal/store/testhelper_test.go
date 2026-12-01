package store

import (
	"os"
	"testing"
)

// openTestStore 连接测试用 PostgreSQL（RA_TEST_PG_DSN），并清空所有业务表。
//
// 没有设置 RA_TEST_PG_DSN 时直接跳过：数据库连不上不应该让 go test 失败，
// 需要跑数据库用例的环境（本机 ra-pg + remoteassist_test 库）显式设置即可，例如：
//
//	$env:RA_TEST_PG_DSN='postgres://ra:ra@127.0.0.1:5432/remoteassist_test?sslmode=disable'
//	go test -p 1 ./...
//
// 必须加 -p 1：不同包的用例会并行跑，而它们共用同一个测试库，
// 各自开头的 TRUNCATE 会把对方正在用的数据清掉。
func openTestStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("RA_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("未设置 RA_TEST_PG_DSN，跳过数据库测试")
	}
	s, err := Open(dsn)
	if err != nil {
		t.Fatalf("连接测试数据库失败: %v", err)
	}
	_, err = s.db.Exec(`TRUNCATE users, bots, sessions, audit_log, contexts,
		context_grants, context_requests, context_segments, replay_settings,
		user_prefs, chat_messages RESTART IDENTITY CASCADE`)
	if err != nil {
		s.Close()
		t.Fatalf("清空测试数据失败: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
