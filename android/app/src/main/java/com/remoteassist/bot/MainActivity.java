package com.remoteassist.bot;

import android.app.Activity;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.media.projection.MediaProjectionManager;
import android.os.Build;
import android.os.Bundle;
import android.provider.Settings;
import android.text.InputType;
import android.view.ViewGroup;
import android.widget.Button;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;

/**
 * 被控端界面：填服务器地址 → 申请录屏授权 → 前台服务开始共享。
 * 界面只负责发起与展示状态，实际抓屏/连接都在 ScreenService 里。
 */
public class MainActivity extends Activity implements ScreenService.Ui {

    private static final int REQ_CAPTURE = 1001;
    private static final int REQ_NOTIFY = 1002;

    private SharedPreferences prefs;
    private EditText addrIn;
    private EditText nameIn;
    private TextView statusView;
    private TextView accView;
    private TextView idView;

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        prefs = getSharedPreferences("ra", MODE_PRIVATE);
        setContentView(buildUi());
        askNotificationPermission();
    }

    private ScrollView buildUi() {
        int pad = dp(20);
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(pad, pad, pad, pad);
        root.setBackgroundColor(0xFFF6F7F9);

        TextView title = new TextView(this);
        title.setText("远程协助 · 被控端");
        title.setTextSize(22);
        title.setTextColor(0xFF111111);
        root.addView(title);

        TextView tip = new TextView(this);
        tip.setText("本机只提供屏幕接管：把画面共享给协助者，并接受对方的触控操作。终端、文件、声音暂不支持。");
        tip.setTextSize(13);
        tip.setTextColor(0xFF666666);
        tip.setPadding(0, dp(8), 0, dp(18));
        root.addView(tip);

        root.addView(label("服务器地址（如 10.0.2.2:8080）"));
        addrIn = new EditText(this);
        addrIn.setSingleLine(true);
        addrIn.setInputType(InputType.TYPE_CLASS_TEXT);
        addrIn.setText(prefs.getString("addr", "10.0.2.2:8080"));
        root.addView(addrIn, matchWidth(dp(8)));

        root.addView(label("本机名称"));
        nameIn = new EditText(this);
        nameIn.setSingleLine(true);
        nameIn.setText(prefs.getString("name", "安卓手机"));
        root.addView(nameIn, matchWidth(dp(8)));

        Button start = new Button(this);
        start.setText("开始共享屏幕");
        start.setOnClickListener(v -> requestCapture());
        root.addView(start, matchWidth(dp(12)));

        Button stop = new Button(this);
        stop.setText("停止共享");
        stop.setOnClickListener(v -> {
            Intent i = new Intent(this, ScreenService.class);
            i.setAction(ScreenService.ACTION_STOP);
            startService(i);
        });
        root.addView(stop, matchWidth(0));

        Button acc = new Button(this);
        acc.setText("打开无障碍设置（触控注入）");
        acc.setOnClickListener(v -> startActivity(new Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS)));
        root.addView(acc, matchWidth(dp(12)));

        accView = new TextView(this);
        accView.setTextSize(13);
        root.addView(accView);

        statusView = new TextView(this);
        statusView.setTextSize(14);
        statusView.setTextColor(0xFF1A5FB4);
        statusView.setPadding(0, dp(12), 0, 0);
        root.addView(statusView);

        idView = new TextView(this);
        idView.setTextSize(12);
        idView.setTextColor(0xFF888888);
        idView.setPadding(0, dp(12), 0, 0);
        root.addView(idView);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(root);
        return scroll;
    }

    private TextView label(String text) {
        TextView t = new TextView(this);
        t.setText(text);
        t.setTextSize(13);
        t.setTextColor(0xFF444444);
        t.setPadding(0, dp(10), 0, 0);
        return t;
    }

    private LinearLayout.LayoutParams matchWidth(int topMargin) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.topMargin = topMargin;
        return lp;
    }

    private int dp(int v) {
        return Math.round(v * getResources().getDisplayMetrics().density);
    }

    private void askNotificationPermission() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU
                && checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS)
                != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{android.Manifest.permission.POST_NOTIFICATIONS}, REQ_NOTIFY);
        }
    }

    private void requestCapture() {
        String addr = addrIn.getText().toString().trim();
        String name = nameIn.getText().toString().trim();
        if (addr.isEmpty()) {
            statusView.setText("请先填写服务器地址");
            return;
        }
        prefs.edit().putString("addr", addr).putString("name", name).apply();
        MediaProjectionManager mgr = (MediaProjectionManager) getSystemService(MEDIA_PROJECTION_SERVICE);
        startActivityForResult(mgr.createScreenCaptureIntent(), REQ_CAPTURE);
    }

    @Override
    protected void onActivityResult(int requestCode, int resultCode, Intent data) {
        super.onActivityResult(requestCode, resultCode, data);
        if (requestCode != REQ_CAPTURE) {
            return;
        }
        if (resultCode != RESULT_OK || data == null) {
            statusView.setText("已取消录屏授权");
            return;
        }
        Intent svc = new Intent(this, ScreenService.class);
        svc.setAction(ScreenService.ACTION_START);
        svc.putExtra(ScreenService.EXTRA_ADDR, addrIn.getText().toString().trim());
        svc.putExtra(ScreenService.EXTRA_NAME, nameIn.getText().toString().trim());
        svc.putExtra(ScreenService.EXTRA_CODE, resultCode);
        svc.putExtra(ScreenService.EXTRA_DATA, data);
        startForegroundService(svc);
        statusView.setText("正在启动屏幕共享…");
    }

    private boolean accessibilityOn() {
        String list = Settings.Secure.getString(getContentResolver(),
                Settings.Secure.ENABLED_ACCESSIBILITY_SERVICES);
        if (list == null) {
            return false;
        }
        String me = getPackageName() + "/" + Touch.class.getName();
        for (String s : list.split(":")) {
            if (s.equalsIgnoreCase(me)) {
                return true;
            }
        }
        return false;
    }

    @Override
    protected void onResume() {
        super.onResume();
        ScreenService.ui = this;
        if (!ScreenService.lastStatus.isEmpty()) {
            statusView.setText(ScreenService.lastStatus);
        }
        boolean on = accessibilityOn();
        accView.setTextColor(on ? 0xFF2E7D32 : 0xFFB3261E);
        accView.setText(on ? "触控注入：无障碍已开启" : "触控注入：无障碍未开启，协助者将无法操作");
        String id = prefs.getString("userID", "");
        String tk = prefs.getString("token", "");
        idView.setText(id.isEmpty()
                ? "机器 ID：尚未注册（首次连接后自动分配）"
                : "机器 ID：" + id + (tk.isEmpty() ? "" : "（令牌已保存）"));
    }

    @Override
    protected void onPause() {
        if (ScreenService.ui == this) {
            ScreenService.ui = null;
        }
        super.onPause();
    }

    @Override
    public void onStatus(String text) {
        statusView.setText(text);
        String id = prefs.getString("userID", "");
        if (!id.isEmpty()) {
            idView.setText("机器 ID：" + id + "（令牌已保存）");
        }
    }
}
