package com.remoteassist.bot;

import android.util.Base64;

import java.io.ByteArrayOutputStream;
import java.io.EOFException;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.security.SecureRandom;

/**
 * 最小 WebSocket 客户端（RFC 6455）。
 *
 * 只实现与 helper 通信所需的子集：文本帧、分片拼接、ping/pong、close。
 * 客户端发出的帧必须加掩码（服务端会拒绝未加掩码的帧）。
 * 不引入 OkHttp 等第三方库，APK 只依赖 Android 框架。
 */
final class Ws {

    private static final SecureRandom RND = new SecureRandom();

    private final Socket socket;
    private final InputStream in;
    private final OutputStream out;

    private Ws(Socket socket) throws IOException {
        this.socket = socket;
        this.in = socket.getInputStream();
        this.out = socket.getOutputStream();
    }

    /**
     * 建立 TCP 连接并完成 WebSocket 握手（自签路径 /ws）。
     */
    static Ws connect(String host, int port, String path, int timeoutMs) throws IOException {
        Socket s = new Socket();
        s.connect(new InetSocketAddress(host, port), timeoutMs);
        s.setTcpNoDelay(true);
        s.setSoTimeout(0); // 长连接：不设读超时，靠心跳判断存活

        byte[] nonce = new byte[16];
        RND.nextBytes(nonce);
        String key = Base64.encodeToString(nonce, Base64.NO_WRAP);

        OutputStream o = s.getOutputStream();
        String req = "GET " + path + " HTTP/1.1\r\n"
                + "Host: " + host + ":" + port + "\r\n"
                + "Upgrade: websocket\r\n"
                + "Connection: Upgrade\r\n"
                + "Sec-WebSocket-Key: " + key + "\r\n"
                + "Sec-WebSocket-Version: 13\r\n"
                + "\r\n";
        o.write(req.getBytes("UTF-8"));
        o.flush();

        InputStream in = s.getInputStream();
        String status = readLine(in);
        if (status == null || !status.contains("101")) {
            s.close();
            throw new IOException("握手失败: " + status);
        }
        // 丢掉应答头，直到空行
        while (true) {
            String line = readLine(in);
            if (line == null || line.isEmpty()) {
                break;
            }
        }
        return new Ws(s);
    }

    private static String readLine(InputStream in) throws IOException {
        ByteArrayOutputStream buf = new ByteArrayOutputStream(64);
        while (true) {
            int b = in.read();
            if (b < 0) {
                return buf.size() == 0 ? null : buf.toString("UTF-8");
            }
            if (b == '\n') {
                byte[] a = buf.toByteArray();
                int n = a.length;
                if (n > 0 && a[n - 1] == '\r') {
                    n--;
                }
                return new String(a, 0, n, "UTF-8");
            }
            buf.write(b);
        }
    }

    /** 发送一个文本帧（客户端→服务端，带掩码） */
    void sendText(String text) throws IOException {
        sendFrame(0x1, text.getBytes("UTF-8"));
    }

    private void sendFrame(int opcode, byte[] payload) throws IOException {
        int len = payload.length;
        ByteArrayOutputStream b = new ByteArrayOutputStream(len + 14);
        b.write(0x80 | opcode); // FIN + opcode
        if (len < 126) {
            b.write(0x80 | len);
        } else if (len <= 0xFFFF) {
            b.write(0x80 | 126);
            b.write((len >>> 8) & 0xFF);
            b.write(len & 0xFF);
        } else {
            b.write(0x80 | 127);
            long l = len;
            for (int i = 7; i >= 0; i--) {
                b.write((int) ((l >>> (8 * i)) & 0xFF));
            }
        }
        byte[] mask = new byte[4];
        RND.nextBytes(mask);
        b.write(mask, 0, 4);
        byte[] masked = new byte[len];
        for (int i = 0; i < len; i++) {
            masked[i] = (byte) (payload[i] ^ mask[i & 3]);
        }
        b.write(masked, 0, len);

        synchronized (out) {
            out.write(b.toByteArray());
            out.flush();
        }
    }

    /**
     * 读一条完整的文本消息（自动拼接分片、自动回 pong）。
     * 连接被对端关闭时抛 EOFException。
     */
    String readText() throws IOException {
        ByteArrayOutputStream acc = null;
        while (true) {
            int b0 = in.read();
            if (b0 < 0) {
                throw new EOFException("连接已关闭");
            }
            boolean fin = (b0 & 0x80) != 0;
            int opcode = b0 & 0x0F;

            int b1 = readByte();
            boolean masked = (b1 & 0x80) != 0;
            long len = b1 & 0x7F;
            if (len == 126) {
                len = ((long) readByte() << 8) | readByte();
            } else if (len == 127) {
                len = 0;
                for (int i = 0; i < 8; i++) {
                    len = (len << 8) | readByte();
                }
            }
            byte[] mask = masked ? readN(4) : null;
            byte[] data = readN((int) len);
            if (mask != null) {
                for (int i = 0; i < data.length; i++) {
                    data[i] ^= mask[i & 3];
                }
            }

            if (opcode == 0x8) {
                throw new EOFException("服务端关闭连接");
            }
            if (opcode == 0x9) {
                sendFrame(0xA, data); // ping → pong
                continue;
            }
            if (opcode == 0xA) {
                continue;
            }
            if (opcode == 0x0) {
                if (acc != null) {
                    acc.write(data);
                }
            } else {
                acc = new ByteArrayOutputStream(Math.max(data.length, 256));
                acc.write(data);
            }
            if (fin) {
                if (acc == null) {
                    acc = new ByteArrayOutputStream(0);
                }
                return new String(acc.toByteArray(), "UTF-8");
            }
        }
    }

    private int readByte() throws IOException {
        int b = in.read();
        if (b < 0) {
            throw new EOFException("连接已关闭");
        }
        return b;
    }

    private byte[] readN(int n) throws IOException {
        byte[] buf = new byte[n];
        int off = 0;
        while (off < n) {
            int r = in.read(buf, off, n - off);
            if (r < 0) {
                throw new EOFException("连接已关闭");
            }
            off += r;
        }
        return buf;
    }

    void close() {
        try {
            socket.close();
        } catch (IOException ignored) {
        }
    }
}
