-- RemoteAssist 协助者端数据库结构（PostgreSQL，schema_version = 7）
-- 由 store.Open 通过 go:embed 内嵌执行；所有建表语句均为幂等（IF NOT EXISTS），
-- 因此重复启动不会破坏已有数据，后续加表加列也无需版本分支。
-- 时间统一存 BIGINT（Unix 秒，0 表示「无」），布尔语义的列用 SMALLINT（0/1）：
-- 与 Go 侧扫描、前端 JSON 都最简单，迁移历史数据也不涉及类型转换。

CREATE TABLE IF NOT EXISTS meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- 控制台账号。
-- role：1 观察者（只读）/ 2 普通用户（可操作）/ 3 管理员（上帝权限）
-- password_hash 为 PBKDF2-HMAC-SHA256 派生结果，salt 每账号独立随机，
-- iterations 单独存列，便于日后提高强度时老账号仍可校验。
CREATE TABLE IF NOT EXISTS users (
    id            BIGSERIAL PRIMARY KEY,
    username      TEXT    NOT NULL UNIQUE,
    display_name  TEXT    NOT NULL DEFAULT '',
    password_hash TEXT    NOT NULL,
    salt          TEXT    NOT NULL,
    iterations    INTEGER NOT NULL,
    role          INTEGER NOT NULL DEFAULT 1,
    disabled      SMALLINT NOT NULL DEFAULT 0,
    token_version BIGINT  NOT NULL DEFAULT 1,
    must_change_password SMALLINT NOT NULL DEFAULT 0,
    created_at    BIGINT  NOT NULL,
    updated_at    BIGINT  NOT NULL,
    last_login_at BIGINT  NOT NULL DEFAULT 0
);

-- 老库补列（v7）：是否必须先改口令。
-- 1 = 当前口令是初始口令或被管理员重置过，登录后只放行「改口令」，
-- 改成功才恢复其它接口，避免默认口令长期留在生产环境。
ALTER TABLE users ADD COLUMN IF NOT EXISTS must_change_password SMALLINT NOT NULL DEFAULT 0;

-- 连接过的被控机。
-- min_role：能看到并操作该机器所需的最低角色（默认 2=普通用户，
-- 即观察者默认看不到任何机器，需要管理员按需下调到 1）。
CREATE TABLE IF NOT EXISTS bots (
    id         TEXT PRIMARY KEY,
    name       TEXT    NOT NULL DEFAULT '',
    os         TEXT    NOT NULL DEFAULT '',
    min_role   INTEGER NOT NULL DEFAULT 2,
    note       TEXT    NOT NULL DEFAULT '',
    token      TEXT    NOT NULL DEFAULT '',
    first_seen BIGINT  NOT NULL,
    last_seen  BIGINT  NOT NULL
);

-- 老库补列（v6）：机器注册令牌。
-- 首次注册时由服务端下发、被控端存进 config.json，之后每次上线都要带上，
-- 防止只知道 botID 的人冒充这台机器接收指令。空串表示还没绑定（老数据）。
ALTER TABLE bots ADD COLUMN IF NOT EXISTS token TEXT NOT NULL DEFAULT '';

-- 登录会话。JWT 只携带 sid，真正的有效期与撤销状态以本表为准：
-- 登出写 revoked_at，改密码/改权限/停用账号则 users.token_version + 1。
CREATE TABLE IF NOT EXISTS sessions (
    id            TEXT PRIMARY KEY,
    user_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token_version BIGINT NOT NULL,
    created_at    BIGINT NOT NULL,
    expires_at    BIGINT NOT NULL,
    revoked_at    BIGINT NOT NULL DEFAULT 0,
    ip            TEXT   NOT NULL DEFAULT '',
    user_agent    TEXT   NOT NULL DEFAULT ''
);

-- 审计日志：登录/登出，以及用户与机器等级的每一次变更。
-- 不设外键，账号删除后历史记录仍然保留。
CREATE TABLE IF NOT EXISTS audit_log (
    id       BIGSERIAL PRIMARY KEY,
    at       BIGINT NOT NULL,
    user_id  BIGINT NOT NULL DEFAULT 0,
    username TEXT   NOT NULL DEFAULT '',
    action   TEXT   NOT NULL,
    target   TEXT   NOT NULL DEFAULT '',
    detail   TEXT   NOT NULL DEFAULT '',
    ip       TEXT   NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_sessions_user    ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);
CREATE INDEX IF NOT EXISTS idx_audit_at         ON audit_log(at);
CREATE INDEX IF NOT EXISTS idx_users_role       ON users(role);

-- ---------------------------------------------------------------------------
-- 操作上下文（Ctx）：一个用户在一台 bot 上的一条独立操作线。
-- 关系是「用户ID → botID → 操作上下文」；被控端为每条上下文起一个独立 shell。
-- ---------------------------------------------------------------------------

-- 上下文本体：1:1 绑定 (bot, owner)。
-- id 由 store.CtxID(botID, ownerID) 确定性生成，与协议 ctxID、内存态三处保持一致。
-- cwd 是该上下文最后一次命令结束时的工作目录，bot 重启后据此重建现场。
CREATE TABLE IF NOT EXISTS contexts (
    id             TEXT PRIMARY KEY,
    bot_id         TEXT   NOT NULL,
    owner_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title          TEXT   NOT NULL DEFAULT '',
    cwd            TEXT   NOT NULL DEFAULT '',
    created_at     BIGINT NOT NULL,
    updated_at     BIGINT NOT NULL,
    last_active_at BIGINT NOT NULL DEFAULT 0,
    UNIQUE(bot_id, owner_id)
);

-- 已生效的观看/接续授权：长期有效，直到 owner 主动撤销。
-- mode：watch（只读观看）| operate（可接续输入）
CREATE TABLE IF NOT EXISTS context_grants (
    id         BIGSERIAL PRIMARY KEY,
    context_id TEXT   NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
    grantee_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    mode       TEXT   NOT NULL,
    granted_at BIGINT NOT NULL,
    UNIQUE(context_id, grantee_id)
);

-- 申请记录：同意后转成 grant，但申请历史保留（state 不可回退）。
CREATE TABLE IF NOT EXISTS context_requests (
    id           BIGSERIAL PRIMARY KEY,
    context_id   TEXT   NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
    requester_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    mode         TEXT   NOT NULL,
    state        TEXT   NOT NULL DEFAULT 'pending', -- pending | accepted | rejected
    created_at   BIGINT NOT NULL,
    answered_at  BIGINT NOT NULL DEFAULT 0
);

-- 命令历史回放：按「段（一条命令跑完）」持久化各上下文的原始输出。
-- 重连（helper 重启 / bot 重启）后据此把上次的终端画面重新喂给浏览器，
-- 等价于「关掉终端前的画面还在」。data 为已剥离提示符哨兵的原始字节。
-- 保留量由管理员在「命令历史回放」面板设定（按条数或按天数，二选一），
-- 超出部分立即删除、不可恢复，因此本表不会无限增长。
CREATE TABLE IF NOT EXISTS context_segments (
    id         BIGSERIAL PRIMARY KEY,
    context_id TEXT   NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
    seq        INTEGER NOT NULL,
    cwd        TEXT   NOT NULL DEFAULT '',
    data       BYTEA  NOT NULL,
    at         BIGINT NOT NULL
);

-- 回放保留策略（单行表，id 恒为 1）。
-- mode = count：每条上下文最多保留 max_count 段（默认）；
-- mode = days ：只保留最近 max_days 天内产生的段。
-- 两者语义冲突，故设计为二选一；管理员保存后服务端立即按新策略清理。
CREATE TABLE IF NOT EXISTS replay_settings (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    mode       TEXT    NOT NULL DEFAULT 'count',
    max_count  INTEGER NOT NULL DEFAULT 200,
    max_days   INTEGER NOT NULL DEFAULT 7,
    updated_at BIGINT  NOT NULL DEFAULT 0
);

-- 用户级偏好（独立表而不是给 users 加列，后续加偏好项不必改老表）。
-- watch_default = 1：该用户所有上下文默认对所有人开放只读。
CREATE TABLE IF NOT EXISTS user_prefs (
    user_id       BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    watch_default SMALLINT NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_contexts_owner   ON contexts(owner_id);
CREATE INDEX IF NOT EXISTS idx_contexts_bot     ON contexts(bot_id);
CREATE INDEX IF NOT EXISTS idx_grants_grantee   ON context_grants(grantee_id);
CREATE INDEX IF NOT EXISTS idx_requests_context ON context_requests(context_id);
CREATE INDEX IF NOT EXISTS idx_ctx_segments_ctx ON context_segments(context_id, seq);

-- ---------------------------------------------------------------------------
-- 运维聊天室（公共频道）
-- ---------------------------------------------------------------------------

-- kind：text 普通发言 / alert 告警 / notice 公告（管理员发布，界面置顶展示）
--       / file 文件（图片可预览，其它只能下载）。
-- 发送者信息冗余存一份（username/display_name/role）：账号改名或删除后，
-- 历史消息仍然保持当时的署名，不会变成「未知用户」。
-- bot_id：告警指向的机器（可为空），前端据此渲染机器标签。
-- file_*：文件消息的元数据；文件字节存在 helper 的 files 目录里（按 file_id 命名），
-- 数据库只记 id/名字/大小/类型。body 仍保存文件名，沿用现有的关键字搜索。
CREATE TABLE IF NOT EXISTS chat_messages (
    id           BIGSERIAL PRIMARY KEY,
    kind         TEXT    NOT NULL DEFAULT 'text',
    user_id      BIGINT  NOT NULL DEFAULT 0,
    username     TEXT    NOT NULL DEFAULT '',
    display_name TEXT    NOT NULL DEFAULT '',
    role         INTEGER NOT NULL DEFAULT 1,
    body         TEXT    NOT NULL DEFAULT '',
    bot_id       TEXT    NOT NULL DEFAULT '',
    file_id      TEXT    NOT NULL DEFAULT '',
    file_name    TEXT    NOT NULL DEFAULT '',
    file_size    BIGINT  NOT NULL DEFAULT 0,
    file_mime    TEXT    NOT NULL DEFAULT '',
    created_at   BIGINT  NOT NULL
);

-- 老库补列（v5 新增文件消息）：建表语句对已存在的表不生效，只能逐列补齐。
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS file_id   TEXT   NOT NULL DEFAULT '';
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS file_name TEXT   NOT NULL DEFAULT '';
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS file_size BIGINT NOT NULL DEFAULT 0;
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS file_mime TEXT   NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_chat_id      ON chat_messages(id DESC);
CREATE INDEX IF NOT EXISTS idx_chat_notice  ON chat_messages(kind, id DESC);
CREATE INDEX IF NOT EXISTS idx_chat_file    ON chat_messages(file_id) WHERE file_id <> '';
