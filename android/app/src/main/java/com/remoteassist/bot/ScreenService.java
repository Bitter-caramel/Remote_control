package com.remoteassist.bot;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.Service;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.ServiceInfo;
import android.graphics.Bitmap;
import android.graphics.Canvas;
import android.graphics.Paint;
import android.graphics.PixelFormat;
import android.graphics.Rect;
import android.hardware.display.DisplayManager;
import android.hardware.display.VirtualDisplay;
import android.media.Image;
import android.media.ImageReader;
import android.media.projection.MediaProjection;
import android.media.projection.MediaProjectionManager;
import android.os.Build;
import android.os.Handler;
import android.os.HandlerThread;
import android.os.IBinder;
import android.os.Looper;
import android.os.SystemClock;
import android.util.Base64;
import android.util.DisplayMetrics;
import android.util.Log;

import org.json.JSONException;
import org.json.JSONObject;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.nio.ByteBuffer;

/**
 * 被控端前台服务：抓屏 + 长连接。
 *
 * 生命周期要点（Android 14+ 强校验）：必须先 startForeground(mediaProjection)，
 * 再调用 MediaProjectionManager.getMediaProjection()，否则直接抛安全异常。
 * 因此录屏授权结果由界面通过 Intent 传进来，服务里先起前台通知再取投影。
 */
public class ScreenService extends Service implements Client.Sink, ImageReader.OnImageAvailableListener {

    static final String ACTION_START = "com.remoteassist.bot.START";
    static final String ACTION_STOP = "com.remoteassist.bot.STOP";
    static final String EXTRA_ADDR = "addr";
    static final String EXTRA_NAME = "name";
    static final String EXTRA_CODE = "code";
    static final String EXTRA_DATA = "data";

    private static final String TAG = "RABot";
    private static final String CHANNEL = "ra-bot";
    private static final int NOTIF_ID = 1001;

    /** 界面用来显示进度；界面不在前台时为 null */
    interface Ui {
        void onStatus(String text);
    }

    static volatile Ui ui;
    static volatile String lastStatus = "";

    private static final Handler MAIN = new Handler(Looper.getMainLooper());

    private SharedPreferences prefs;
    private Client client;
    private MediaProjection projection;
    private VirtualDisplay display;
    private ImageReader reader;
    private HandlerThread capThread;
    private Handler capHandler;

    // 抓屏参数（服务端 rd_start 下发，钳制在协议允许的范围内）
    private int targetW = 1280;
    private int targetFps = 15;
    private int quality = 70;

    private int screenW;
    private int screenH;
    private int densityDpi;
    private volatile boolean streaming;
    private long seq;
    private long lastFrameAt;
    private long statAt;
    private int frames;
    private long bytes;

    // 复用的位图/缓冲区，避免每帧分配几十 MB 触发 GC
    private Bitmap rawBmp;
    private Bitmap scaledBmp;
    private Canvas scaledCanvas;
    private final Paint paint = new Paint(Paint.FILTER_BITMAP_FLAG);
    private final ByteArrayOutputStream jpegBuf = new ByteArrayOutputStream(256 * 1024);

    @Override
    public void onCreate() {
        super.onCreate();
        prefs = getSharedPreferences("ra", MODE_PRIVATE);
        capThread = new HandlerThread("ra-capture");
        capThread.start();
        capHandler = new Handler(capThread.getLooper());
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        if (intent == null) {
            return START_NOT_STICKY;
        }
        if (ACTION_STOP.equals(intent.getAction())) {
            status("已停止共享");
            stopSelf();
            return START_NOT_STICKY;
        }

        // 顺序不能反：先前台、后取投影
        startForegroundNotification();

        if (intent.hasExtra(EXTRA_DATA)) {
            // 界面重新走了一次录屏授权：先丢掉旧连接与旧抓屏，按新授权重建
            releaseAll();
        }
        if (projection == null) {
            setupProjection(intent);
        }
        if (projection == null) {
            status("未获得录屏授权，无法共享屏幕");
            return START_NOT_STICKY;
        }

        if (client == null) {
            String addr = intent.getStringExtra(EXTRA_ADDR);
            if (addr == null || addr.isEmpty()) {
                addr = prefs.getString("addr", "10.0.2.2:8080");
            }
            String name = intent.getStringExtra(EXTRA_NAME);
            if (name == null || name.isEmpty()) {
                name = prefs.getString("name", "安卓手机");
            }
            String host = addr;
            int port = 8080;
            int i = addr.lastIndexOf(':');
            if (i > 0) {
                host = addr.substring(0, i);
                try {
                    port = Integer.parseInt(addr.substring(i + 1).trim());
                } catch (NumberFormatException ignored) {
                }
            }
            client = new Client(host, port,
                    prefs.getString("userID", ""),
                    prefs.getString("token", ""),
                    name, this);
            client.start();
            status("正在连接 " + host + ":" + port + " …");
        }
        return START_STICKY;
    }

    // ---------------------------------------------------------------- 前台通知

    private void startForegroundNotification() {
        NotificationManager nm = (NotificationManager) getSystemService(NOTIFICATION_SERVICE);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            NotificationChannel ch = new NotificationChannel(CHANNEL, "远程协助", NotificationManager.IMPORTANCE_LOW);
            ch.setShowBadge(false);
            nm.createNotificationChannel(ch);
        }
        Notification.Builder b = Build.VERSION.SDK_INT >= Build.VERSION_CODES.O
                ? new Notification.Builder(this, CHANNEL)
                : new Notification.Builder(this);
        Notification n = b.setContentTitle("远程协助 · 被控端")
                .setContentText("屏幕共享服务运行中")
                .setSmallIcon(android.R.drawable.ic_menu_camera)
                .setOngoing(true)
                .build();
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            startForeground(NOTIF_ID, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION);
        } else {
            startForeground(NOTIF_ID, n);
        }
    }

    // ---------------------------------------------------------------- 录屏投影

    private void setupProjection(Intent intent) {
        int code = intent.getIntExtra(EXTRA_CODE, 0);
        Intent data = intent.getParcelableExtra(EXTRA_DATA);
        if (data == null) {
            return;
        }
        MediaProjectionManager mgr = (MediaProjectionManager) getSystemService(MEDIA_PROJECTION_SERVICE);
        MediaProjection p;
        try {
            p = mgr.getMediaProjection(code, data);
        } catch (Exception e) {
            status("获取录屏权限失败：" + e.getMessage());
            return;
        }
        if (p == null) {
            return;
        }
        p.registerCallback(new MediaProjection.Callback() {
            @Override
            public void onStop() {
                stopCapture();
                status("系统已停止屏幕共享，请重新点「开始共享屏幕」");
            }
        }, MAIN);
        projection = p;

        DisplayMetrics dm = getResources().getDisplayMetrics();
        screenW = dm.widthPixels;
        screenH = dm.heightPixels;
        densityDpi = dm.densityDpi;
    }

    /** 断开连接、释放投影（重新授权时使用） */
    private void releaseAll() {
        if (client != null) {
            client.close();
            client = null;
        }
        stopCaptureInternal();
        if (projection != null) {
            try {
                projection.stop();
            } catch (Exception ignored) {
            }
            projection = null;
        }
    }

    // ---------------------------------------------------------------- 抓屏

    private synchronized void startCapture(int w, int fps, int q) {
        if (projection == null) {
            return;
        }
        if (screenW <= 0 || screenH <= 0) {
            DisplayMetrics dm = getResources().getDisplayMetrics();
            screenW = dm.widthPixels;
            screenH = dm.heightPixels;
            densityDpi = dm.densityDpi;
        }
        targetW = Math.max(480, Math.min(w, 1920));
        targetFps = Math.max(5, Math.min(fps, 30));
        quality = Math.max(30, Math.min(q, 90));

        // Android 14+ 一个 MediaProjection 只允许建一次 VirtualDisplay（释放后不能重建），
        // 所以抓屏管线在本次授权内只建一次：rd_stop 只是暂停，rd_start 恢复并更新参数。
        if (display == null || reader == null) {
            try {
                reader = ImageReader.newInstance(screenW, screenH, PixelFormat.RGBA_8888, 3);
                reader.setOnImageAvailableListener(this, capHandler);
                display = projection.createVirtualDisplay("ra-screen", screenW, screenH, densityDpi,
                        DisplayManager.VIRTUAL_DISPLAY_FLAG_AUTO_MIRROR,
                        reader.getSurface(), null, capHandler);
            } catch (Exception e) {
                status("启动抓屏失败：" + e.getMessage());
                stopCaptureInternal();
                return;
            }
        }

        frames = 0;
        bytes = 0;
        seq = 0;
        lastFrameAt = 0;
        statAt = SystemClock.uptimeMillis();
        streaming = true;
        status("开始共享屏幕 " + screenW + "x" + screenH
                + "（目标宽 " + Math.min(targetW, screenW) + "，" + targetFps + "fps）");
    }

    /** 暂停推流（保留 VirtualDisplay，下次 rd_start 直接复用） */
    private synchronized void stopCapture() {
        if (!streaming) {
            return;
        }
        streaming = false;
        status("已停止共享屏幕");
    }

    /** 真正释放抓屏管线（重新授权 / 服务销毁时用） */
    private synchronized void stopCaptureInternal() {
        streaming = false;
        if (display != null) {
            display.release();
            display = null;
        }
        if (reader != null) {
            reader.setOnImageAvailableListener(null, null);
            reader.close();
            reader = null;
        }
    }

    @Override
    public void onImageAvailable(ImageReader r) {
        Image img = null;
        try {
            img = r.acquireLatestImage();
        } catch (Exception e) {
            return;
        }
        if (img == null) {
            return;
        }
        try {
            if (!streaming) {
                return; // 没有观看者时只把帧丢弃，保留管线
            }
            long now = SystemClock.uptimeMillis();
            int gap = 1000 / Math.max(targetFps, 1);
            if (now - lastFrameAt < gap) {
                return; // 限帧：丢掉这帧
            }
            lastFrameAt = now;
            encodeAndSend(img);
            maybeReportStats(now);
        } catch (Throwable t) {
            Log.w(TAG, "画面处理失败: " + t);
        } finally {
            img.close();
        }
    }

    private void encodeAndSend(Image img) throws IOException {
        Image.Plane plane = img.getPlanes()[0];
        int pixStride = plane.getPixelStride();
        int rowStride = plane.getRowStride();
        int pw = img.getWidth();
        int ph = img.getHeight();
        if (pixStride != 4 || pw <= 0 || ph <= 0) {
            return;
        }
        ByteBuffer buf = plane.getBuffer();

        Bitmap src;
        if (rowStride == pw * 4 && buf.remaining() >= rowStride * ph) {
            // 常见情况：行间没有额外填充，整块拷贝即可
            if (rawBmp == null || rawBmp.getWidth() != pw || rawBmp.getHeight() != ph) {
                rawBmp = Bitmap.createBitmap(pw, ph, Bitmap.Config.ARGB_8888);
            }
            buf.rewind();
            rawBmp.copyPixelsFromBuffer(buf);
            src = rawBmp;
        } else {
            // 行尾有填充：按行拷贝成紧凑缓冲
            byte[] row = new byte[pw * 4];
            byte[] tight = new byte[pw * ph * 4];
            for (int y = 0; y < ph; y++) {
                buf.position(y * rowStride);
                buf.get(row, 0, row.length);
                System.arraycopy(row, 0, tight, y * row.length, row.length);
            }
            if (rawBmp == null || rawBmp.getWidth() != pw || rawBmp.getHeight() != ph) {
                rawBmp = Bitmap.createBitmap(pw, ph, Bitmap.Config.ARGB_8888);
            }
            rawBmp.copyPixelsFromBuffer(ByteBuffer.wrap(tight));
            src = rawBmp;
        }

        // 协议要求按目标宽度缩放，但绝不放大小屏（手机宽度通常小于 1280）
        int tw = Math.min(targetW, pw);
        if (tw < 64) {
            tw = 64;
        }
        int th = Math.max(1, Math.round(ph * (tw / (float) pw)));

        if (scaledBmp == null || scaledBmp.getWidth() != tw || scaledBmp.getHeight() != th) {
            scaledBmp = Bitmap.createBitmap(tw, th, Bitmap.Config.ARGB_8888);
            scaledCanvas = new Canvas(scaledBmp);
        }
        scaledCanvas.drawBitmap(src, new Rect(0, 0, pw, ph), new Rect(0, 0, tw, th), paint);

        jpegBuf.reset();
        scaledBmp.compress(Bitmap.CompressFormat.JPEG, quality, jpegBuf);
        byte[] jpeg = jpegBuf.toByteArray();
        if (jpeg.length == 0) {
            return;
        }
        bytes += jpeg.length;
        frames++;
        seq++;

        JSONObject m = new JSONObject();
        try {
            m.put("type", "rd_frame");
            m.put("rdSeq", seq);
            m.put("rdWidth", tw);
            m.put("rdHeight", th);
            m.put("data", Base64.encodeToString(jpeg, Base64.NO_WRAP));
        } catch (JSONException e) {
            return;
        }
        if (client != null) {
            client.send(m);
        }
    }

    private void maybeReportStats(long now) {
        long span = now - statAt;
        if (span < 1000) {
            return;
        }
        int fps = (int) (frames * 1000 / span);
        int kbps = (int) (bytes / 1024 * 1000 / span);
        frames = 0;
        bytes = 0;
        statAt = now;

        JSONObject m = new JSONObject();
        try {
            m.put("type", "rd_status");
            m.put("rdFPS", fps);
            m.put("rdKBps", kbps);
            m.put("rdWidth", scaledBmp == null ? 0 : scaledBmp.getWidth());
            m.put("rdHeight", scaledBmp == null ? 0 : scaledBmp.getHeight());
        } catch (JSONException e) {
            return;
        }
        if (client != null) {
            client.send(m);
        }
    }

    // ---------------------------------------------------------------- Client.Sink

    @Override
    public void onStatus(String text) {
        status(text);
    }

    @Override
    public void onRegistered(String userID, String token) {
        prefs.edit().putString("userID", userID).putString("token", token).apply();
    }

    @Override
    public void onMessage(JSONObject m) {
        String type = m.optString("type");
        switch (type) {
            case "rd_start":
                startCapture(m.optInt("rdWidth", 1280), m.optInt("rdFPS", 15), m.optInt("rdQuality", 70));
                break;
            case "rd_stop":
                stopCapture();
                break;
            case "rd_input":
                Touch.input(m.optJSONObject("rdInput"));
                break;
            case "rd_audio_start":
            case "rd_audio_stop":
                // 手机端暂不采集声音
                break;
            case "ctx_open":
                // 只做屏幕接管：明确回错误，避免前端一直等终端
                replyCtxOpen(m.optString("ctxID"));
                break;
            default:
                break;
        }
    }

    private void replyCtxOpen(String ctxID) {
        JSONObject m = new JSONObject();
        try {
            m.put("type", "ctx_opened");
            m.put("ctxID", ctxID);
            m.put("err", "该设备仅支持屏幕接管（不提供终端）");
        } catch (JSONException e) {
            return;
        }
        if (client != null) {
            client.send(m);
        }
    }

    private static void status(String text) {
        lastStatus = text;
        Log.i(TAG, text);
        final Ui u = ui;
        if (u != null) {
            final String t = text;
            MAIN.post(new Runnable() {
                @Override
                public void run() {
                    u.onStatus(t);
                }
            });
        }
    }

    @Override
    public void onDestroy() {
        if (client != null) {
            client.close();
            client = null;
        }
        stopCaptureInternal();
        if (projection != null) {
            try {
                projection.stop();
            } catch (Exception ignored) {
            }
            projection = null;
        }
        if (capThread != null) {
            capThread.quitSafely();
        }
        super.onDestroy();
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }
}
