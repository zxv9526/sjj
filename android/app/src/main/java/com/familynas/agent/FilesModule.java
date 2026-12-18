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
 * 底部导航四页：聊天 / 家庭 / 文件 / 设置（文件与家庭位置已互换）。
 * 聊天服务跑在客户小主机上，服务器地址在设置页填写；
 * 未连接时聊天页可本地发消息预览，连接后经 HTTP 发送到小主机。
 */
/** 模块：FilesModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class FilesModule extends FamilyModule {
    protected LinearLayout buildFilesPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(BG);
        page.addView(pageTitle("文件"));

        LinearLayout storage = card();
        storage.addView(text("小主机存储", 18, DARK, true));
        filesStorageView = text("未连接小主机", 15, GRAY, false);
        filesStorageView.setPadding(0, dp(8), 0, 0);
        storage.addView(filesStorageView);
        View bar = new View(this);
        bar.setBackground(roundBg(Color.parseColor("#E0E0E0"), 4));
        LinearLayout.LayoutParams blp = matchWrap(12);
        blp.height = dp(8);
        bar.setLayoutParams(blp);
        storage.addView(bar);
        TextView cap = text("容量信息连接小主机后显示", 13, GRAY, false);
        cap.setPadding(0, dp(8), 0, 0);
        storage.addView(cap);
        page.addView(storage);

        LinearLayout folders = card();
        folders.addView(text("文件夹", 18, DARK, true));
        String[][] items = {{"🖼", "照片"}, {"🎬", "视频"}, {"📄", "文档"},
                {"🎵", "音乐"}, {"⬇", "下载"}, {"💾", "备份"}};
        for (String[] it : items) folders.addView(fileRow(it[0], it[1], "—"));
        page.addView(folders);

        LinearLayout recent = card();
        recent.addView(text("最近文件", 18, DARK, true));
        recent.addView(fileRow("🗂", "暂无文件", "连接小主机后显示"));
        page.addView(recent);

        LinearLayout actions = new LinearLayout(this);
        actions.setOrientation(LinearLayout.VERTICAL);
        actions.setPadding(dp(20), 0, dp(20), dp(20));
        Button refreshBtn = button("刷新", Color.parseColor("#EEEEEE"), DARK);
        refreshBtn.setOnClickListener(v -> { checkChatConnection(); refreshFiles(); });
        actions.addView(refreshBtn);
        page.addView(actions);
        return page;
    }

    protected View fileRow(String icon, String name, String desc) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        row.setPadding(0, dp(14), 0, 0);
        TextView ic = text(icon, 20, DARK, false);
        ic.setGravity(Gravity.CENTER);
        ic.setBackground(roundBg(BG, 10));
        ic.setLayoutParams(new LinearLayout.LayoutParams(dp(44), dp(44)));
        row.addView(ic);
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setPadding(dp(14), 0, 0, 0);
        col.addView(text(name, 17, DARK, true));
        col.addView(text(desc, 14, GRAY, false));
        row.addView(col);
        row.setOnClickListener(v -> Toast.makeText(this,
                "文件功能开发中，连接小主机后可用", Toast.LENGTH_SHORT).show());
        return row;
    }

    protected void refreshFiles() {
        if (filesStorageView == null) return;
        String base = serverBase();
        filesStorageView.setText(base.isEmpty()
                ? "未连接小主机（去“设置”填写服务器地址）"
                : (chatConnected ? "已连接：" + base : "未连接：" + base));
        filesStorageView.setTextColor(chatConnected ? GREEN
                : Color.parseColor("#B00020"));
    }

    // ---------- 家庭页 ----------

    /**
     * 家庭页：只显示联系人列表，顶部是多人视频聊天按钮。
     * 点按钮弹出联系人勾选框，勾选谁就邀请谁加入多人视频（通话界面占位）。
     * 进入本页时由 showPage 拉取最新联系人（loadMembers）。
     */
}
