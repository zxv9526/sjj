package com.familynas.agent;

import android.Manifest;
import android.app.Activity;
import android.content.ClipData;
import android.content.ClipboardManager;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.graphics.Typeface;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.view.Gravity;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.File;
import java.io.InputStreamReader;
import java.net.HttpURLConnection;
import java.net.URL;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

public class MainActivity extends Activity {
    private TextView statusView;
    private TextView codeView;
    private Button startStopBtn;
    private String pairingCode = "";
    private final Handler handler = new Handler(Looper.getMainLooper());
    private final ExecutorService io = Executors.newSingleThreadExecutor();
    private boolean polling;

    @Override
    protected void onCreate(Bundle b) {
        super.onCreate(b);
        if (Build.VERSION.SDK_INT >= 33
                && checkSelfPermission(Manifest.permission.POST_NOTIFICATIONS)
                != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.POST_NOTIFICATIONS}, 1);
        }
        setContentView(buildLayout());
        refreshButtons();
    }

    private int dp(int v) {
        return (int) (v * getResources().getDisplayMetrics().density);
    }

    private TextView text(String s, int sp, int color, boolean bold) {
        TextView t = new TextView(this);
        t.setText(s);
        t.setTextSize(sp);
        t.setTextColor(color);
        if (bold) t.setTypeface(Typeface.DEFAULT_BOLD);
        t.setLineSpacing(0, 1.3f);
        return t;
    }

    private Button button(String s, int bg, int fg) {
        Button btn = new Button(this);
        btn.setText(s);
        btn.setTextSize(17);
        btn.setTextColor(fg);
        btn.setBackgroundColor(bg);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(56));
        lp.topMargin = dp(12);
        btn.setLayoutParams(lp);
        return btn;
    }

    private ScrollView buildLayout() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(dp(24), dp(32), dp(24), dp(32));
        root.setBackgroundColor(Color.WHITE);

        TextView title = text("家庭 NAS 助手", 28, Color.parseColor("#111111"), true);
        title.setGravity(Gravity.CENTER);
        root.addView(title);

        statusView = text("未启动", 20, Color.parseColor("#555555"), true);
        statusView.setGravity(Gravity.CENTER);
        statusView.setPadding(dp(16), dp(14), dp(16), dp(14));
        statusView.setBackgroundColor(Color.parseColor("#F5F5F5"));
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        slp.topMargin = dp(20);
        statusView.setLayoutParams(slp);
        root.addView(statusView);

        TextView codeLabel = text("把下面的配对码发给客服：", 16,
                Color.parseColor("#333333"), false);
        codeLabel.setPadding(0, dp(24), 0, dp(8));
        root.addView(codeLabel);

        codeView = text("启动后显示配对码", 19, Color.parseColor("#111111"), true);
        codeView.setGravity(Gravity.CENTER);
        codeView.setPadding(dp(16), dp(20), dp(16), dp(20));
        codeView.setBackgroundColor(Color.parseColor("#EEF6FF"));
        codeView.setTextIsSelectable(true);
        root.addView(codeView);

        startStopBtn = button("启动", Color.parseColor("#07C160"), Color.WHITE);
        startStopBtn.setOnClickListener(v -> toggleAgent());
        root.addView(startStopBtn);

        Button copyBtn = button("复制配对码", Color.parseColor("#EEEEEE"),
                Color.parseColor("#111111"));
        copyBtn.setOnClickListener(v -> copyCode());
        root.addView(copyBtn);

        Button openBtn = button("打开本地界面", Color.parseColor("#EEEEEE"),
                Color.parseColor("#111111"));
        openBtn.setOnClickListener(v -> openLocalUi());
        root.addView(openBtn);

        TextView tip = text(
                "\n使用说明：\n"
                        + "1. 点“启动”，等待显示配对码\n"
                        + "2. 复制配对码发给客服，等待远程检测\n"
                        + "3. 客服操作时会弹窗通知你确认\n"
                        + "4. 请保持本应用运行，不要划掉后台\n\n"
                        + "本地界面里有暂停远程控制按钮，随时可以暂停客服操作。",
                15, Color.parseColor("#666666"), false);
        root.addView(tip);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(root);
        return scroll;
    }

    private boolean agentBinaryExists() {
        return new File(getApplicationInfo().nativeLibraryDir,
                "libnasagent.so").exists();
    }

    private void toggleAgent() {
        Intent i = new Intent(this, AgentService.class);
        if (AgentService.isRunning()) {
            i.setAction(AgentService.ACTION_STOP);
            startService(i);
            statusView.setText("已停止");
            codeView.setText("启动后显示配对码");
            pairingCode = "";
        } else {
            if (!agentBinaryExists()) {
                statusView.setText("缺少 agent 组件，请安装完整版 APK");
                Toast.makeText(this, "缺少 agent 组件，请安装完整版 APK",
                        Toast.LENGTH_LONG).show();
                return;
            }
            i.setAction(AgentService.ACTION_START);
            if (Build.VERSION.SDK_INT >= 26) {
                startForegroundService(i);
            } else {
                startService(i);
            }
            statusView.setText("正在启动…");
        }
        handler.postDelayed(this::refreshButtons, 800);
    }

    private void refreshButtons() {
        boolean running = AgentService.isRunning();
        startStopBtn.setText(running ? "停止" : "启动");
        startStopBtn.setBackgroundColor(Color.parseColor(
                running ? "#B00020" : "#07C160"));
        if (!running && !agentBinaryExists()) {
            statusView.setText("缺少 agent 组件，请安装完整版 APK");
        }
    }

    private void copyCode() {
        if (pairingCode.isEmpty()) {
            Toast.makeText(this, "还没有配对码，先点启动并等待连接",
                    Toast.LENGTH_SHORT).show();
            return;
        }
        ClipboardManager cm = getSystemService(ClipboardManager.class);
        if (cm != null) {
            cm.setPrimaryClip(ClipData.newPlainText("pairing", pairingCode));
            Toast.makeText(this, "已复制，发给客服即可", Toast.LENGTH_SHORT).show();
        }
    }

    private void openLocalUi() {
        try {
            startActivity(new Intent(Intent.ACTION_VIEW,
                    Uri.parse("http://127.0.0.1:18080")));
        } catch (Exception e) {
            Toast.makeText(this, "打不开本地界面，请先启动",
                    Toast.LENGTH_SHORT).show();
        }
    }

    private final Runnable poll = new Runnable() {
        @Override
        public void run() {
            if (!polling) return;
            io.execute(MainActivity.this::fetchStatus);
            handler.postDelayed(this, 2000);
        }
    };

    private void fetchStatus() {
        try {
            HttpURLConnection c = (HttpURLConnection) new URL(
                    "http://127.0.0.1:18080/uistatus").openConnection();
            c.setConnectTimeout(1500);
            c.setReadTimeout(1500);
            StringBuilder sb = new StringBuilder();
            try (BufferedReader r = new BufferedReader(
                    new InputStreamReader(c.getInputStream()))) {
                String line;
                while ((line = r.readLine()) != null) sb.append(line);
            }
            JSONObject o = new JSONObject(sb.toString());
            String status = o.optString("status", "");
            String hostname = o.optString("hostname", "");
            String token = o.optString("token", "");
            boolean failed = o.optBoolean("failed", false);
            boolean needActivation = o.optBoolean("need_activation", false);
            handler.post(() -> {
                if (needActivation) {
                    statusView.setText("需要激活码，请打开本地界面粘贴");
                } else if (failed) {
                    statusView.setText("连接失败，请检查网络后重试");
                } else if (!hostname.isEmpty()) {
                    statusView.setText(status.isEmpty() ? "已连接客服" : status);
                }
                if (!hostname.isEmpty() && !token.isEmpty()) {
                    pairingCode = hostname + "\n" + token;
                    codeView.setText(pairingCode);
                }
                refreshButtons();
            });
        } catch (Exception ignored) {
            // agent 未启动或端口未就绪，下一轮再试
        }
    }

    @Override
    protected void onResume() {
        super.onResume();
        polling = true;
        handler.post(poll);
        refreshButtons();
    }

    @Override
    protected void onPause() {
        polling = false;
        handler.removeCallbacks(poll);
        super.onPause();
    }
}
