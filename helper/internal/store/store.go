// Package store 协助者端的持久化层：
// 账号与权限、机器等级、登录会话、审计日志、操作上下文、命令历史回放、运维聊天室。
//
// 数据库为 PostgreSQL（pgx 的 database/sql 驱动），单机部署只需本机有一个 PG 实例：
// 连接串由环境变量 RA_PG_DSN 覆盖，默认连本机 5432 的 remoteassist 库。
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// 角色档位：数值越大权限越高，"能看/能操作" 一律用数值比较
const (
	RoleObserver = 1 // 观察者：只能看，不能输入
	RoleOperator = 2 // 普通用户：可操作机器
	RoleAdmin    = 3 // 管理员：上帝权限
)

// schemaVersion 当前数据库结构版本，写入 meta 表，供后续迁移判断。
// v2：新增操作上下文相关表（contexts / context_grants / context_requests / user_prefs）。
// v3：段历史改由 context_segments 承载（新增原始输出，支持命令历史回放），
// 并新增回放保留策略表 replay_settings。
// v4：迁移到 PostgreSQL，并新增运维聊天室 chat_messages。
// v5：聊天室支持文件消息（chat_messages 新增 file_* 列）。
// v6：机器表新增注册令牌（bots.token），被控端上线必须带令牌。
// v7：账号表新增 must_change_password（初始口令/被重置口令需先修改）。
const schemaVersion = 7

// DefaultDSN 默认连接串：本机 PG（由 docker 容器 ra-pg 提供）。
// 生产/换库时用环境变量 RA_PG_DSN 覆盖。
const DefaultDSN = "postgres://ra:ra@127.0.0.1:5432/remoteassist?sslmode=disable"

//go:embed schema.sql
var schemaSQL string

// RoleName 角色中文名（前端与 DOS 面板共用同一套文案）
func RoleName(role int) string {
	switch role {
	case RoleAdmin:
		return "管理员"
	case RoleOperator:
		return "普通用户"
	case RoleObserver:
		return "观察者"
	default:
		return "未知"
	}
}

// ValidRole 是否为合法角色档位
func ValidRole(role int) bool { return role >= RoleObserver && role <= RoleAdmin }

// DefaultBotMinRole 新发现的机器默认最低可见角色
const DefaultBotMinRole = RoleOperator

// Store 数据库句柄。所有方法并发安全（内部 database/sql 连接池）。
type Store struct {
	db  *sql.DB
	dsn string // 已脱敏的连接串，仅用于日志与错误提示
}

// Open 连接（库不存在需预先建好）并完成建表。dsn 为空时用 DefaultDSN。
func Open(dsn string) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		dsn = DefaultDSN
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("数据库连接串无效: %w", err)
	}
	// 控制台与聊天室的并发都不高，连接池开小一点，避免占满 PG 的连接数。
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxIdleTime(30 * time.Minute)

	// 连接重试：PG 容器刚拉起时可能还没就绪，短重试几次再报错，
	// 比「一键启动脚本先起容器后起程序」时偶发失败要友好。
	var pingErr error
	for attempt := 1; attempt <= 3; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		pingErr = db.PingContext(ctx)
		cancel()
		if pingErr == nil {
			break
		}
		if attempt < 3 {
			time.Sleep(time.Second)
		}
	}
	if pingErr != nil {
		db.Close()
		return nil, fmt.Errorf("连接数据库失败: %w", pingErr)
	}
	s := &Store{db: db, dsn: redactDSN(dsn)}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库
func (s *Store) Close() error { return s.db.Close() }

// DSN 连接串（口令已脱敏，可安全写日志）
func (s *Store) DSN() string { return s.dsn }

// migrate 建表并登记结构版本；已存在则原样保留（幂等）。
func (s *Store) migrate() error {
	if _, err := s.db.Exec(schemaSQL); err != nil {
		return fmt.Errorf("初始化数据库结构失败: %w", err)
	}
	_, err := s.db.Exec(`INSERT INTO meta(key, value) VALUES('schema_version', $1)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		strconv.Itoa(schemaVersion))
	if err != nil {
		return fmt.Errorf("登记数据库版本失败: %w", err)
	}
	return nil
}

// isUnique 判断是否唯一约束冲突（PG SQLSTATE 23505）。
// 不靠错误文本匹配：文案随语言/版本变化，错误码才是稳定的。
func isUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// redactDSN 把连接串里的口令替换成 ****，避免日志泄漏。
func redactDSN(dsn string) string {
	if i := strings.Index(dsn, "://"); i >= 0 {
		rest := dsn[i+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			if colon := strings.Index(rest[:at], ":"); colon >= 0 {
				return dsn[:i+3] + rest[:colon] + ":****" + rest[at:]
			}
		}
	}
	return dsn
}

// ---------- 时间与布尔的时间戳转换 ----------

func toTS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromTS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
