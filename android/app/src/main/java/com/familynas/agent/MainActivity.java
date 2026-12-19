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
        showPage(0);
        // 恢复上次的聊天记录与消息游标（重启不丢、只拉新消息）；
        // 没有缓存（首次/换服务器）才显示欢迎语
        if (!loadChatCache()) {
            addSystemMsg("欢迎来到家庭聊天。连接小主机后，家人发的消息会出现在这里。");
        }
        checkChatConnection();
        handler.postDelayed(msgPollRunnable, 1000);
    }

    // ---------- 基础控件 ----------

    protected View buildLayout() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(Color.WHITE);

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

        View divider = new View(this);
        divider.setBackgroundColor(Color.parseColor("#E5E5E5"));
        divider.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(1)));
        root.addView(divider);

        LinearLayout nav = new LinearLayout(this);
        nav.setOrientation(LinearLayout.HORIZONTAL);
        nav.setBackgroundColor(Color.WHITE);
        String[] labels = {"💬 聊天", "🏠 家庭", "📁 文件", "🤖 AI", "⚙ 设置"};
        for (int i = 0; i < labels.length; i++) {
            final int idx = i;
            TextView item = text(labels[i], 16, GRAY, false);
            item.setGravity(Gravity.CENTER);
            // 底部多留 padding 把按钮文字抬高，避开全面屏手势区；
            // padding 区域仍可点击，手指不用精准点到文字。
            item.setPadding(0, dp(12), 0, dp(32));
            item.setLayoutParams(new LinearLayout.LayoutParams(0,
                    LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
            item.setOnClickListener(v -> showPage(idx));
            navItems[i] = item;
            nav.addView(item);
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
        for (int i = 0; i < navItems.length; i++) {
            navItems[i].setTextColor(i == idx ? GREEN : GRAY);
            navItems[i].setTypeface(i == idx
                    ? Typeface.DEFAULT_BOLD : Typeface.DEFAULT);
        }
        if (idx == 0) checkChatConnection();
        if (idx == 1) loadMembers();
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
        handler.removeCallbacks(msgPollRunnable); // 后台不轮询，省电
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
