package com.remoteassist.bot;

import android.util.Log;

import org.json.JSONException;
import org.json.JSONObject;

/**
 * 与 helper 之间的长连接：注册、心跳、断线重连。
 *
 * 协议与仓库里的 user/protocol/message.go 完全一致（JSON over WebSocket）：
 * 连上后第一条必须发 register，空 userID 表示新机器，服务端在 register_ack
 * 里下发 userID + token，必须保存下来，之后每次重连都带上。
 */
final class Client {

    private static final String TAG = "RABot";

    interface Sink {
        /** 面向用户的进度/错误提示 */
        void onStatus(String text);

        /** 服务端下发了（新的）身份，需要持久化 */
        void onRegistered(String userID, String token);

        /** 其余业务消息（rd_start / rd_stop / rd_input / ctx_open …） */
        void onMessage(JSONObject msg);
    }

    private final Sink sink;
    private final String host;
    private final int port;
    private final String name;

    private volatile boolean running = true;
    private volatile Ws ws;
    private volatile String userID;
    private volatile String token;

    Client(String host, int port, String userID, String token, String name, Sink sink) {
        this.host = host;
        this.port = port;
        this.userID = userID == null ? "" : userID;
        this.token = token == null ? "" : token;
        this.name = name == null ? "" : name;
        this.sink = sink;
    }

    void start() {
        Thread net = new Thread(this::netLoop, "ra-net");
        net.setDaemon(true);
        net.start();

        Thread beat = new Thread(this::beatLoop, "ra-beat");
        beat.setDaemon(true);
        beat.start();
    }

    void close() {
        running = false;
        Ws cur = ws;
        if (cur != null) {
            cur.close();
        }
    }

    /** 发送一条已组装好的 JSON 消息；连接不可用时静默丢弃 */
    void send(JSONObject msg) {
        Ws cur = ws;
        if (cur == null) {
            return;
        }
        try {
            cur.sendText(msg.toString());
        } catch (Exception e) {
            Log.w(TAG, "发送失败: " + e);
            cur.close();
        }
    }

    private void netLoop() {
        while (running) {
            Ws sock = null;
            try {
                sock = Ws.connect(host, port, "/ws", 8000);
                ws = sock;

                JSONObject reg = new JSONObject();
                reg.put("type", "register");
                if (!userID.isEmpty()) {
                    reg.put("userID", userID);
                }
                if (!token.isEmpty()) {
                    reg.put("token", token);
                }
                reg.put("os", "android/" + android.os.Build.VERSION.RELEASE);
                reg.put("name", name);
                sock.sendText(reg.toString());
                status("已连接服务器，正在注册…");

                while (running) {
                    String text = sock.readText();
                    if (text == null) {
                        break;
                    }
                    handle(text);
                }
            } catch (Exception e) {
                if (running) {
                    Log.w(TAG, "连接中断: " + e);
                }
            } finally {
                ws = null;
                if (sock != null) {
                    sock.close();
                }
            }
            if (!running) {
                break;
            }
            status("连接已断开，3 秒后重连…");
            try {
                Thread.sleep(3000);
            } catch (InterruptedException e) {
                break;
            }
        }
    }

    private void handle(String text) {
        JSONObject m;
        try {
            m = new JSONObject(text);
        } catch (JSONException e) {
            return;
        }
        String type = m.optString("type");
        if ("register_ack".equals(type)) {
            String err = m.optString("err");
            if (!err.isEmpty()) {
                // 令牌不匹配等致命错误：重连也没用，停下等用户处理
                status("注册被拒绝：" + err);
                running = false;
                Ws cur = ws;
                if (cur != null) {
                    cur.close();
                }
                return;
            }
            String id = m.optString("userID");
            if (!id.isEmpty()) {
                userID = id;
            }
            String tk = m.optString("token");
            if (!tk.isEmpty()) {
                token = tk;
            }
            sink.onRegistered(userID, token);
            status("已上线，机器 ID：" + userID);
            return;
        }
        sink.onMessage(m);
    }

    private void beatLoop() {
        while (running) {
            try {
                Thread.sleep(5000);
            } catch (InterruptedException e) {
                return;
            }
            if (!running) {
                return;
            }
            try {
                JSONObject beat = new JSONObject();
                beat.put("type", "heartbeat");
                send(beat);
            } catch (JSONException ignored) {
            }
        }
    }

    private void status(String text) {
        if (sink != null) {
            sink.onStatus(text);
        }
    }
}
