package com.familynas.agent;

import android.Manifest;
import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipData;
import android.database.Cursor;
import android.graphics.BitmapFactory;
import android.provider.OpenableColumns;
import android.widget.ImageView;
import android.content.ClipboardManager;
import android.content.DialogInterface;
import android.content.Intent;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.media.MediaPlayer;
import android.media.MediaRecorder;
import android.net.Uri;
import android.net.wifi.WifiManager;
import android.os.Build;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.view.Gravity;
import android.view.MotionEvent;
import android.view.View;
import android.widget.Button;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONObject;

import java.io.BufferedReader;
import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.InputStream;
import java.io.InputStreamReader;
import java.io.OutputStream;
import java.net.DatagramPacket;
import java.net.DatagramSocket;
import java.net.HttpURLConnection;
import java.net.Inet4Address;
import java.net.InetAddress;
import java.net.InterfaceAddress;
import java.net.NetworkInterface;
import java.net.SocketTimeoutException;
import java.net.URL;
import java.net.URLEncoder;
import java.nio.charset.StandardCharsets;
import java.text.SimpleDateFormat;
import java.util.Date;
import java.util.Locale;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/**
 * 底部导航五页：聊天 / 家庭 / 文件 / AI / 设置（文件与家庭位置已互换）。
 * 聊天服务跑在客户小主机上，服务器地址在设置页填写；
 * 未连接时聊天页可本地发消息预览，连接后经 HTTP 发送到小主机。
 */
public class MainActivity extends AiModule {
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
        // recreate（切换大字简洁/深色模式）后恢复原页面，不跳回聊天页
        int restorePage = b == null ? 0 : b.getInt("current_page", 0);
        showPage(restorePage >= 0 && restorePage <= 4 ? restorePage : 0);
        // 恢复上次的聊天记录与消息游标（重启不丢、只拉新消息）；
        // 没有缓存（首次/换服务器）才显示欢迎语
        if (!loadChatCache()) {
            addSystemMsg("欢迎来到家庭聊天。连接小主机后，家人发的消息会出现在这里。");
        }
        checkChatConnection();
        handler.postDelayed(msgPollRunnable, 1000);
        // 自启恢复：组网服务此前在运行但进程被杀/开机后没拉起来时，
        // 打开 App 即自动恢复（用户主动停止过则不恢复，见 AgentService）
        AgentService.restoreIfWasRunning(this);
        maybeShowDisplayChoice();
    }

    @Override
    protected void onSaveInstanceState(Bundle out) {
        super.onSaveInstanceState(out);
        out.putInt("current_page", currentPage);
    }

    /**
     * 首启二选一：大字简洁（默认开）/ 标准。选后保存开关与已选标记，不再弹；
     * 老用户已存过开关值（含已存 false）视为已选过，保持其选择、不弹窗。
     * 选标准时界面是按默认大字简洁建的，需 recreate 才生效（恢复原页面）。
     */
    protected void maybeShowDisplayChoice() {
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        if (p.contains(KEY_ELDER) || p.getBoolean(KEY_DISPLAY_CHOSEN, false)) return;
        new AlertDialog.Builder(this)
                .setTitle("选择显示方式")
                .setMessage("大字简洁：字更大、按钮更大，看得清点得准（推荐）。\n"
                        + "标准：字号和按钮是常规大小。\n"
                        + "之后可在「设置 → 显示与易用」里随时切换。")
                .setCancelable(false)
                .setPositiveButton("大字简洁", (d, w) -> {
                    p.edit().putBoolean(KEY_ELDER, true)
                            .putBoolean(KEY_DISPLAY_CHOSEN, true).apply();
                    elderMode = true;
                })
                .setNegativeButton("标准", (d, w) -> {
                    p.edit().putBoolean(KEY_ELDER, false)
                            .putBoolean(KEY_DISPLAY_CHOSEN, true).apply();
                    recreate();
                })
                .show();
    }

    // ---------- 基础控件 ----------

    protected View buildLayout() {
        initTheme();
        // 状态栏颜色跟随主题；浅色模式用深色状态栏图标
        getWindow().setStatusBarColor(cCard);
        getWindow().setNavigationBarColor(cCard);
        // 边到边：内容延伸到状态栏/导航栏下，安全区由下方 WindowInsets 还原
        if (Build.VERSION.SDK_INT >= 30) {
            getWindow().setDecorFitsSystemWindows(false);
        } else {
            getWindow().getDecorView().setSystemUiVisibility(
                    View.SYSTEM_UI_FLAG_LAYOUT_STABLE
                            | View.SYSTEM_UI_FLAG_LAYOUT_FULLSCREEN
                            | View.SYSTEM_UI_FLAG_LAYOUT_HIDE_NAVIGATION);
        }
        if (!darkMode && Build.VERSION.SDK_INT >= 23) {
            getWindow().getDecorView().setSystemUiVisibility(
                    getWindow().getDecorView().getSystemUiVisibility()
                            | View.SYSTEM_UI_FLAG_LIGHT_STATUS_BAR);
        }
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(cBg);
        // 全面屏适配：用 WindowInsets 给根布局加上下安全区，
        // 替代原来导航文字固定 dp(32) 底部留白（手势条/挖孔都准）。
        root.setOnApplyWindowInsetsListener((v, insets) -> {
            v.setPadding(insets.getSystemWindowInsetLeft(),
                    insets.getSystemWindowInsetTop(),
                    insets.getSystemWindowInsetRight(),
                    insets.getSystemWindowInsetBottom());
            return insets;
        });

        // 断线横幅：未连接时顶部醒目提示，点击去设置；恢复自动消失
        connBanner = text("", SP_SUB, Color.WHITE, true);
        connBanner.setGravity(Gravity.CENTER);
        connBanner.setBackgroundColor(0xFFE65100);
        connBanner.setPadding(dp(16), dp(10), dp(16), dp(10));
        connBanner.setMinHeight(dp(TOUCH_MIN));
        connBanner.setVisibility(View.GONE);
        connBanner.setOnClickListener(v -> showPage(4));
        root.addView(connBanner);

        FrameLayout content = new FrameLayout(this);
        content.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        chatPage = buildChatPage();
        familyPage = buildFamilyPage();
        filesPage = buildFilesPage();
        aiPage = buildAiPage();
        settingsPage = buildSettingsPage();
        content.addView(chatPage);
        content.addView(familyPage);
        content.addView(filesPage);
        content.addView(aiPage);
        content.addView(settingsPage);
        root.addView(content);
        styleInputs(root);

        View divider = new View(this);
        divider.setBackgroundColor(cDivider);
        divider.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(1)));
        root.addView(divider);

        // 底部导航：纯文字 + 选中胶囊底（去掉 emoji，图标风格统一），
        // 每项触控高度 56dp；聊天项右上角未读角标。
        LinearLayout nav = new LinearLayout(this);
        nav.setOrientation(LinearLayout.HORIZONTAL);
        nav.setBackgroundColor(cCard);
        nav.setPadding(dp(6), dp(6), dp(6), dp(6));
        String[] labels = {"聊天", "家庭", "文件", "AI", "设置"};
        for (int i = 0; i < labels.length; i++) {
            final int idx = i;
            FrameLayout cell = new FrameLayout(this);
            cell.setLayoutParams(new LinearLayout.LayoutParams(0, dp(touchDp(56)), 1f));
            TextView item = text(labels[i], SP_HEAD, cSub, false);
            item.setGravity(Gravity.CENTER);
            FrameLayout.LayoutParams ilp = new FrameLayout.LayoutParams(
                    FrameLayout.LayoutParams.MATCH_PARENT,
                    FrameLayout.LayoutParams.MATCH_PARENT);
            ilp.setMargins(dp(4), dp(4), dp(4), dp(4));
            item.setLayoutParams(ilp);
            cell.addView(item);
            if (i == 0) {
                navBadge = text("", 11, Color.WHITE, true);
                navBadge.setGravity(Gravity.CENTER);
                navBadge.setBackground(roundBg(0xFFFA5151, 10));
                navBadge.setMinWidth(dp(20));
                navBadge.setPadding(dp(5), dp(1), dp(5), dp(1));
                FrameLayout.LayoutParams blp = new FrameLayout.LayoutParams(
                        FrameLayout.LayoutParams.WRAP_CONTENT,
                        FrameLayout.LayoutParams.WRAP_CONTENT,
                        Gravity.TOP | Gravity.END);
                blp.setMargins(0, dp(2), dp(10), 0);
                navBadge.setLayoutParams(blp);
                navBadge.setVisibility(View.GONE);
                cell.addView(navBadge);
            }
            cell.setOnClickListener(v -> showPage(idx));
            navItems[i] = item;
            nav.addView(cell);
        }
        root.addView(nav);
        return root;
    }

    protected void showPage(int idx) {
        if (chatPage == null) return;
        chatPage.setVisibility(idx == 0 ? View.VISIBLE : View.GONE);
        familyPage.setVisibility(idx == 1 ? View.VISIBLE : View.GONE);
        filesPage.setVisibility(idx == 2 ? View.VISIBLE : View.GONE);
        aiPage.setVisibility(idx == 3 ? View.VISIBLE : View.GONE);
        settingsPage.setVisibility(idx == 4 ? View.VISIBLE : View.GONE);
        currentPage = idx;
        updateConnBanner(); // 横幅只在非聊天页显示，与聊天页状态卡去重
        if (idx == 0) { setUnread(0); cancelMessageNotification(); }
        for (int i = 0; i < navItems.length; i++) {
            boolean sel = i == idx;
            navItems[i].setTextColor(sel ? GREEN : cSub);
            navItems[i].setTypeface(sel
                    ? Typeface.DEFAULT_BOLD : Typeface.DEFAULT);
            // 选中胶囊底，未选中透明
            navItems[i].setBackground(sel ? roundBg(cNavSel, 22) : null);
        }
        if (idx == 0) checkChatConnection();
        if (idx == 1) { loadMembers(); loadSystemStatus(); } // 每次进家庭页刷新双系统状态
        if (idx == 2) refreshFiles();
        // 首次进入设置且还没填服务器地址时，自动在局域网找一次小主机（只找一次，不打扰）
        if (idx == 4 && !autoDiscoverTried) {
            autoDiscoverTried = true;
            if (serverBase().isEmpty()
                    && serverInput.getText().toString().trim().isEmpty()) {
                discoverHosts();
            }
        }
    }

    @Override
    protected void onResume() {
        super.onResume();
        polling = true;
        cancelMessageNotification();
        handler.removeCallbacks(poll);
        handler.post(poll);
        handler.removeCallbacks(msgPollRunnable);
        handler.postDelayed(msgPollRunnable, 500);
        refreshButtons();
    }

    @Override
    protected void onPause() {
        if (recording) finishRecording(true);
        persistChatCache();
        polling = false;
        handler.removeCallbacks(poll);
        // 后台降频轮询（30 秒，见 msgPollRunnable）以便新消息通知；
        // 进程被系统杀掉后轮询停止，不假装后台必达
        handler.removeCallbacks(msgPollRunnable);
        handler.postDelayed(msgPollRunnable, 30000);
        super.onPause();
    }

    @Override
    protected void onDestroy() {
        persistChatCache();
        destroyed = true; // 之后 handler 回调一律丢弃，不碰已销毁界面
        handler.removeCallbacksAndMessages(null);
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        if (recording) finishRecording(true);
        releaseRecorder();
        if (player != null) { player.release(); player = null; }
        io.shutdownNow();
        super.onDestroy();
    }
}
