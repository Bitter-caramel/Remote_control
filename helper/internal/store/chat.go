package store

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// chat.go：公共运维聊天室的消息持久化。
//
// 只存消息本身：在线成员、输入状态等瞬时信息由 webui 的聊天室 Hub 维护，
// 不进库。消息里冗余保存发送者当时的账号/显示名/角色，账号改名或删除后
// 历史记录仍保持原样，不会变成「未知用户」。

// 消息类型
const (
	ChatText   = "text"   // 普通发言
	ChatAlert  = "alert"  // 告警（可指向某台机器）
	ChatNotice = "notice" // 公告（管理员发布，界面置顶展示）
	ChatFile   = "file"   // 文件（只由上传接口产生）
)

// ValidChatKind 是否为可主动发送的消息类型
func ValidChatKind(kind string) bool {
	return kind == ChatText || kind == ChatAlert || kind == ChatNotice
}

// ChatMessage 一条聊天室消息
type ChatMessage struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	UserID      int64  `json:"user_id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Role        int    `json:"role"`
	RoleName    string `json:"role_name"`
	Body        string `json:"body"`
	BotID       string `json:"bot_id"` // 告警指向的机器，可为空
	// 文件消息的元数据（kind=file 时非零）。文件字节不在库里，见 files 目录。
	FileID   string    `json:"file_id,omitempty"`
	FileName string    `json:"file_name,omitempty"`
	FileSize int64     `json:"file_size,omitempty"`
	FileMime string    `json:"file_mime,omitempty"`
	At       time.Time `json:"at"`
}

const chatCols = `id, kind, user_id, username, display_name, role, body, bot_id,
	file_id, file_name, file_size, file_mime, created_at`

func scanChat(row interface{ Scan(...any) error }) (*ChatMessage, error) {
	var (
		m  ChatMessage
		at int64
	)
	if err := row.Scan(&m.ID, &m.Kind, &m.UserID, &m.Username, &m.DisplayName,
		&m.Role, &m.Body, &m.BotID, &m.FileID, &m.FileName, &m.FileSize,
		&m.FileMime, &at); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	m.RoleName = RoleName(m.Role)
	m.At = fromTS(at)
	return &m, nil
}

// AppendChat 落一条消息并返回入库后的完整记录（含自增 ID）
func (s *Store) AppendChat(m ChatMessage) (*ChatMessage, error) {
	at := m.At
	if at.IsZero() {
		at = time.Now()
	}
	var id int64
	err := s.db.QueryRow(`INSERT INTO chat_messages
		(kind, user_id, username, display_name, role, body, bot_id,
		 file_id, file_name, file_size, file_mime, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id`,
		m.Kind, m.UserID, m.Username, m.DisplayName, m.Role, m.Body, m.BotID,
		m.FileID, m.FileName, m.FileSize, m.FileMime,
		toTS(at)).Scan(&id)
	if err != nil {
		return nil, err
	}
	m.ID = id
	m.At = fromTS(toTS(at))
	m.RoleName = RoleName(m.Role)
	return &m, nil
}

// ChatByID 按 ID 取消息
func (s *Store) ChatByID(id int64) (*ChatMessage, error) {
	return scanChat(s.db.QueryRow(`SELECT `+chatCols+` FROM chat_messages WHERE id = $1`, id))
}

// ChatFileByID 按文件 ID 取文件消息（file_id 随机且不可变，命中一条即可）。
func (s *Store) ChatFileByID(fileID string) (*ChatMessage, error) {
	return scanChat(s.db.QueryRow(`SELECT `+chatCols+` FROM chat_messages
		WHERE file_id = $1 ORDER BY id DESC LIMIT 1`, fileID))
}

// ChatFileIDs 列出所有仍被消息引用的文件 ID（用于清理磁盘上的孤儿文件）。
func (s *Store) ChatFileIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT file_id FROM chat_messages WHERE file_id <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ListChat 取历史消息，按时间正序返回（前端直接 append）。
// beforeID > 0 表示「比这条更早的」，用于向上翻页；0 表示最新一页。
// limit 超出上限时夹到 200（而不是偷偷换成 100）——调用方按 200 分页才不会漏消息。
func (s *Store) ListChat(beforeID int64, limit int) ([]ChatMessage, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 200 {
		limit = 200
	}
	query := `SELECT ` + chatCols + ` FROM chat_messages ORDER BY id DESC LIMIT $1`
	args := []any{limit}
	if beforeID > 0 {
		query = `SELECT ` + chatCols + ` FROM chat_messages WHERE id < $1 ORDER BY id DESC LIMIT $2`
		args = []any{beforeID, limit}
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// 倒序取（保证取到的是最近 N 条），再反转成时间正序
	list := make([]ChatMessage, 0, limit)
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list, nil
}

// SearchChat 按关键字搜索最近的消息（不区分大小写的包含匹配），时间正序返回。
// 只服务控制台的「搜索聊天记录」，不参与 before/after 分页。
func (s *Store) SearchChat(keyword string, limit int) ([]ChatMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	// 用户输入的 % _ \ 按普通字符处理，否则一个 "%" 就能搜出全部消息
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(keyword)
	rows, err := s.db.Query(`SELECT `+chatCols+` FROM chat_messages
		WHERE body ILIKE $1 ESCAPE '\' ORDER BY id DESC LIMIT $2`, "%"+esc+"%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]ChatMessage, 0, limit)
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 倒序取的是最近 N 条，界面按时间正序展示
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list, nil
}

// ListChatAfter 取比 afterID 更新的消息（时间正序），用于 WebSocket 断线重连后补齐。
func (s *Store) ListChatAfter(afterID int64, limit int) ([]ChatMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+chatCols+` FROM chat_messages
		WHERE id > $1 ORDER BY id ASC LIMIT $2`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]ChatMessage, 0, limit)
	for rows.Next() {
		m, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *m)
	}
	return list, rows.Err()
}

// PruneChat 清理聊天室历史：只保留最新 keep 条，并删除超过 maxAge 的旧消息。
// 公告不做特殊保留——条数上限本身已能保住近期公告，否则「永久钉子」会越积越多。
// 第二个返回值是被清理消息对应的文件 ID（去重前的原始列表），
// 文件字节存在 helper 的磁盘目录里，由调用方据此删除。
func (s *Store) PruneChat(keep int, maxAge time.Duration) (int64, []string, error) {
	if keep <= 0 {
		keep = 5000
	}
	var (
		total int64
		files []string
	)

	// 1) 超出条数上限的旧消息（按 ID 保序，ID 即写入顺序）
	rows, err := s.db.Query(`DELETE FROM chat_messages WHERE id <= COALESCE(
		(SELECT MAX(id) - $1 FROM chat_messages), 0) RETURNING file_id`, keep)
	if err != nil {
		return 0, nil, err
	}
	n, fs, err := collectChatFiles(rows)
	if err != nil {
		return 0, nil, err
	}
	total += n
	files = append(files, fs...)

	// 2) 超过保留期的消息
	if maxAge > 0 {
		rows, err = s.db.Query(`DELETE FROM chat_messages WHERE created_at < $1
			RETURNING file_id`, toTS(time.Now().Add(-maxAge)))
		if err != nil {
			return total, files, err
		}
		n, fs, err = collectChatFiles(rows)
		if err != nil {
			return total, files, err
		}
		total += n
		files = append(files, fs...)
	}
	return total, files, nil
}

// collectChatFiles 统计 DELETE ... RETURNING file_id 的行数并收集非空的文件 ID。
func collectChatFiles(rows *sql.Rows) (int64, []string, error) {
	defer rows.Close()
	var (
		n     int64
		files []string
	)
	for rows.Next() {
		var fid string
		if err := rows.Scan(&fid); err != nil {
			return n, files, err
		}
		n++
		if fid != "" {
			files = append(files, fid)
		}
	}
	return n, files, rows.Err()
}

// LatestNotice 最新一条公告（没有则返回 ErrNotFound）
func (s *Store) LatestNotice() (*ChatMessage, error) {
	return scanChat(s.db.QueryRow(`SELECT ` + chatCols + ` FROM chat_messages
		WHERE kind = 'notice' ORDER BY id DESC LIMIT 1`))
}

// DeleteChat 删除一条消息并返回被删记录（调用方据此广播撤回）。
func (s *Store) DeleteChat(id int64) (*ChatMessage, error) {
	m, err := s.ChatByID(id)
	if err != nil {
		return nil, err
	}
	if err := s.execAffecting(`DELETE FROM chat_messages WHERE id = $1`, id); err != nil {
		return nil, err
	}
	return m, nil
}
