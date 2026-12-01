package com.remoteassist.bot;

import android.accessibilityservice.AccessibilityService;
import android.accessibilityservice.GestureDescription;
import android.graphics.Path;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.util.DisplayMetrics;
import android.util.Log;
import android.view.accessibility.AccessibilityEvent;

import org.json.JSONObject;

import java.util.ArrayList;
import java.util.List;

/**
 * 触控注入：把服务端下发的 rd_input 翻译成无障碍手势。
 *
 * 为什么用无障碍而不是 InputManager：injectInputEvent 需要系统签名权限，
 * 普通 APK 拿不到；AccessibilityService.dispatchGesture 是官方给普通应用的通道。
 * 限制：手势只能整段派发，所以「按住拖动」要等抬手才真正生效（见 finishGesture）。
 */
public class Touch extends AccessibilityService {

    private static final String TAG = "RABot";

    private static volatile Touch inst;
    /** 无障碍服务是否已开启（界面用来提示用户） */
    static volatile boolean enabled;

    private final Handler ui = new Handler(Looper.getMainLooper());

    // 当前这一次触摸的状态
    private boolean pressed;
    private float startX;
    private float startY;
    private long startAt;
    private final List<float[]> pts = new ArrayList<>(); // {x, y, 相对按下时的毫秒}

    private float screenW = 1080f;
    private float screenH = 1920f;

    @Override
    public void onServiceConnected() {
        super.onServiceConnected();
        inst = this;
        enabled = true;
        DisplayMetrics dm = getResources().getDisplayMetrics();
        if (dm.widthPixels > 0) {
            screenW = dm.widthPixels;
            screenH = dm.heightPixels;
        }
        Log.i(TAG, "无障碍服务已连接: " + (int) screenW + "x" + (int) screenH);
    }

    @Override
    public void onAccessibilityEvent(AccessibilityEvent event) {
        // 不读取界面内容，这里不需要事件
    }

    @Override
    public void onInterrupt() {
    }

    @Override
    public boolean onUnbind(android.content.Intent intent) {
        inst = null;
        enabled = false;
        return super.onUnbind(intent);
    }

    @Override
    public void onDestroy() {
        inst = null;
        enabled = false;
        super.onDestroy();
    }

    /** 由网络线程调用：把输入事件交给主线程派发 */
    static void input(JSONObject in) {
        if (in == null) {
            return;
        }
        final Touch self = inst;
        if (self == null) {
            return; // 无障碍没开，直接丢弃
        }
        final JSONObject copy = in;
        self.ui.post(new Runnable() {
            @Override
            public void run() {
                self.handle(copy);
            }
        });
    }

    private void handle(JSONObject in) {
        String kind = in.optString("kind");
        switch (kind) {
            case "down": {
                float x = toX(in.optInt("x"));
                float y = toY(in.optInt("y"));
                pressed = true;
                startX = x;
                startY = y;
                startAt = SystemClock.uptimeMillis();
                pts.clear();
                pts.add(new float[]{x, y, 0});
                break;
            }
            case "move": {
                if (!pressed) {
                    break; // 未按下时的移动只是鼠标悬停，忽略
                }
                float x = toX(in.optInt("x"));
                float y = toY(in.optInt("y"));
                pts.add(new float[]{x, y, SystemClock.uptimeMillis() - startAt});
                break;
            }
            case "up": {
                if (!pressed) {
                    break;
                }
                pressed = false;
                float x = toX(in.optInt("x"));
                float y = toY(in.optInt("y"));
                pts.add(new float[]{x, y, SystemClock.uptimeMillis() - startAt});
                finishGesture(x, y);
                break;
            }
            case "wheel": {
                wheel(in.optInt("delta", 0));
                break;
            }
            case "key": {
                if (in.optBoolean("down", true)) {
                    key(in.optInt("vk", 0));
                }
                break;
            }
            case "release": {
                // 切换操控者：放弃未完成的手势
                pressed = false;
                pts.clear();
                break;
            }
            default:
                break; // text 等暂不支持
        }
    }

    private void finishGesture(float endX, float endY) {
        long dur = SystemClock.uptimeMillis() - startAt;
        float lastX = pts.get(pts.size() - 1)[0];
        float lastY = pts.get(pts.size() - 1)[1];
        double dist = Math.hypot(lastX - startX, lastY - startY);

        if (pts.size() < 3 || dist < 16) {
            if (dur >= 500) {
                stroke(new float[][]{{startX, startY}}, 650); // 长按
            } else {
                stroke(new float[][]{{endX, endY}}, 60); // 点击
            }
            pts.clear();
            return;
        }

        float[][] path = new float[pts.size()][];
        for (int i = 0; i < pts.size(); i++) {
            path[i] = new float[]{pts.get(i)[0], pts.get(i)[1]};
        }
        pts.clear();
        stroke(path, (int) Math.max(80L, Math.min(dur, 3000L)));
    }

    private void wheel(int delta) {
        if (delta == 0) {
            return;
        }
        // 向上滚（delta>0）＝手指往上划
        float cx = screenW / 2f;
        float mid = screenH / 2f;
        float travel = Math.min(screenH * 0.18f, 420f);
        float y1 = delta > 0 ? mid + travel / 2 : mid - travel / 2;
        float y2 = delta > 0 ? mid - travel / 2 : mid + travel / 2;
        stroke(new float[][]{{cx, y1}, {cx, y2}}, 220);
    }

    private void key(int vk) {
        switch (vk) {
            case 0x1B: // Esc
            case 0x08: // Backspace
                performGlobalAction(GLOBAL_ACTION_BACK);
                break;
            case 0x24: // Home
                performGlobalAction(GLOBAL_ACTION_HOME);
                break;
            case 0x09: // Tab：借来当「最近任务」
                performGlobalAction(GLOBAL_ACTION_RECENTS);
                break;
            default:
                break;
        }
    }

    /** 派发一条手势；点时用极短的同点路径，部分机型不接受零长度路径 */
    private void stroke(float[][] points, int duration) {
        Path p = new Path();
        p.moveTo(points[0][0], points[0][1]);
        if (points.length == 1) {
            p.lineTo(points[0][0] + 1f, points[0][1] + 1f);
        } else {
            for (int i = 1; i < points.length; i++) {
                p.lineTo(points[i][0], points[i][1]);
            }
        }
        GestureDescription.StrokeDescription sd =
                new GestureDescription.StrokeDescription(p, 0, Math.max(20, duration));
        GestureDescription gd = new GestureDescription.Builder().addStroke(sd).build();
        try {
            dispatchGesture(gd, null, null);
        } catch (Exception e) {
            Log.w(TAG, "手势派发失败: " + e);
        }
    }

    private float toX(int norm) {
        return Math.max(0, Math.min(65535, norm)) / 65535f * screenW;
    }

    private float toY(int norm) {
        return Math.max(0, Math.min(65535, norm)) / 65535f * screenH;
    }
}
