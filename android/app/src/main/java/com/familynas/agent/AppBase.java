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
/** 模块：AppBase。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class AppBase extends Activity {
    protected abstract void pollMessages();
    protected abstract android.widget.TextView addBubble(String a,String b,boolean c,long d,Runnable e);
    protected abstract void showCallPlaceholder(boolean v);
    protected abstract String mySenderName();
    protected abstract void setChatConn(boolean ok,String msg);
    protected abstract void addSystemMsg(String msg);
    protected abstract void showPage(int idx);
    protected abstract void renderContacts();
    protected abstract void clearChatState();
    protected abstract void renderEntry(ChatEntry e, Runnable onBubbleClick);
    protected abstract void persistChatCache();
    protected abstract void trimChatEntries();
    protected static final String PREFS = "family_nas";
    protected static final String KEY_SERVER = "chat_server";
    protected static final String KEY_NAME = "chat_name";
    protected static final String KEY_FAMILY_TOKEN = "family_token";
    protected static final String KEY_AGENT_TOKEN = "agent_token";
    protected static final String KEY_ELDER = "elder_mode"; // 长辈模式开关

    protected static final int GREEN = 0xFF07C160;
    protected static final int DARK = 0xFF111111;
    protected static final int GRAY = 0xFF666666;
    protected static final int BG = 0xFFF5F5F5;

    // ---- 主题变量（跟随系统深色模式，initTheme 在建界面前赋值）----
    protected boolean darkMode;
    protected int cBg = BG;              // 页面背景
    protected int cCard = Color.WHITE;   // 卡片/顶栏/导航底
    protected int cText = DARK;          // 主文字
    protected int cSub = GRAY;           // 次要文字
    protected int cDivider = 0xFFE5E5E5; // 分割线/进度条底
    protected int cInput = Color.WHITE;  // 输入框底
    protected int cChatBg = 0xFFEDEDED;  // 聊天/AI 页背景
    protected int cDanger = 0xFFB00020;  // 错误/断线
    protected int cNavSel = 0xFFE6F7EE;  // 导航选中胶囊底（浅绿）

    /** 按系统 uiMode 初始化主题色。系统切换深色会重建 Activity（manifest 未声明
        uiMode configChanges），重建时重新走这里，五页统一用变量不硬编码白底。 */
    protected void initTheme() {
        // 长辈模式：建界面前读持久化开关，text()/button() 据此放大字号与触控
        elderMode = getSharedPreferences(PREFS, MODE_PRIVATE)
                .getBoolean(KEY_ELDER, false);
        int mode = getResources().getConfiguration().uiMode
                & android.content.res.Configuration.UI_MODE_NIGHT_MASK;
        darkMode = mode == android.content.res.Configuration.UI_MODE_NIGHT_YES;
        if (darkMode) {
            cBg = 0xFF111111; cCard = 0xFF1E1E1E; cText = 0xFFF2F2F2;
            cSub = 0xFFAAAAAA; cDivider = 0xFF333333; cInput = 0xFF2A2A2A;
            cChatBg = 0xFF161616; cDanger = 0xFFFF6B6B; cNavSel = 0xFF123B26;
        } else {
            cBg = BG; cCard = Color.WHITE; cText = DARK; cSub = GRAY;
            cDivider = 0xFFE5E5E5; cInput = Color.WHITE; cChatBg = 0xFFEDEDED;
            cDanger = 0xFFB00020; cNavSel = 0xFFE6F7EE;
        }
    }

    // ---- 字号三档 / 间距 / 圆角 / 触控统一常量 ----
    protected static final int SP_TITLE = 24;   // 页标题
    protected static final int SP_HEAD = 17;    // 卡片标题/按钮/导航
    protected static final int SP_BODY = 16;    // 正文/输入
    protected static final int SP_SUB = 14;     // 辅助说明
    protected static final int PAD_PAGE = 20;
    protected static final int RADIUS_CARD = 12;
    protected static final int RADIUS_BTN = 10;
    protected static final int RADIUS_INPUT = 8;
    protected static final int TOUCH_MIN = 48;  // 最小触控高度 dp

    // ---- 长辈模式（设置页开关，默认关）：大字号 + 大按钮 ----
    protected boolean elderMode;
    /** 长辈模式字号放大：正文档 +4sp，小字 +3sp，标题不至于撑爆。 */
    protected int scaledSp(int sp) {
        if (!elderMode) return sp;
        return sp + (sp >= 14 ? 4 : 3);
    }
    /** 长辈模式触控高度放大（dp）。 */
    protected int touchDp(int base) {
        return elderMode ? base + 12 : base;
    }

    // 当前页与聊天未读（底部导航角标；轮询收到家人新消息且不在聊天页时累加）
    protected int currentPage;
    protected int unreadCount;
    protected TextView navBadge;
    protected TextView connBanner;

    /** 更新聊天未读角标：0 隐藏，>99 显示 99+。 */
    protected void setUnread(int n) {
        unreadCount = Math.max(0, n);
        if (navBadge == null) return;
        if (unreadCount == 0) { navBadge.setVisibility(View.GONE); return; }
        navBadge.setText(unreadCount > 99 ? "99+" : String.valueOf(unreadCount));
        navBadge.setVisibility(View.VISIBLE);
    }

    /** 空状态：说明 + 行动按钮（家庭空去设置、文件空去上传等）。 */
    protected View emptyState(String title, String desc, String btnText, Runnable action) {
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setGravity(Gravity.CENTER_HORIZONTAL);
        col.setPadding(dp(12), dp(28), dp(12), dp(12));
        TextView t = text(title, SP_HEAD, cText, true);
        t.setGravity(Gravity.CENTER);
        col.addView(t);
        TextView d = text(desc, SP_SUB, cSub, false);
        d.setGravity(Gravity.CENTER);
        d.setPadding(0, dp(8), 0, 0);
        col.addView(d);
        if (btnText != null && action != null) {
            Button b = button(btnText, GREEN, Color.WHITE);
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.WRAP_CONTENT, dp(touchDp(TOUCH_MIN)));
            lp.topMargin = dp(16);
            b.setLayoutParams(lp);
            b.setPadding(dp(28), 0, dp(28), 0);
            b.setOnClickListener(v -> action.run());
            col.addView(b);
        }
        return col;
    }

    /** 深色模式下输入框文字/提示色统一（建完界面后遍历一次）；
        长辈模式下顺带放大未走 text()/button() 的输入框与内联按钮。 */
    protected void styleInputs(View v) {
        if (v instanceof EditText) {
            EditText et = (EditText) v;
            et.setTextColor(cText);
            et.setHintTextColor(cSub);
            if (elderMode && et.getTag() == null) {
                et.setTag("elder_scaled");
                et.setTextSize(android.util.TypedValue.COMPLEX_UNIT_PX,
                        et.getTextSize() + 4 * getResources()
                                .getDisplayMetrics().scaledDensity);
                et.setMinHeight(dp(touchDp(TOUCH_MIN)));
            }
        } else if (elderMode && v instanceof Button && v.getTag() == null) {
            Button b = (Button) v;
            b.setTag("elder_scaled");
            b.setTextSize(android.util.TypedValue.COMPLEX_UNIT_PX,
                    b.getTextSize() + 4 * getResources()
                            .getDisplayMetrics().scaledDensity);
            b.setMinHeight(dp(touchDp(TOUCH_MIN)));
        }
        if (v instanceof android.view.ViewGroup) {
            android.view.ViewGroup g = (android.view.ViewGroup) v;
            for (int i = 0; i < g.getChildCount(); i++) styleInputs(g.getChildAt(i));
        }
    }

    // 设置页
    protected TextView statusView;
    protected Button startStopBtn;
    protected EditText serverInput;
    protected EditText nameInput;
    protected EditText tokenInput;
    protected EditText authKeyInput;
    protected TextView authInfoView; // HC2/tskey 识别摘要（不含机密原文）
    protected EditText controlInput;
    protected EditText ownerTokenInput;
    protected EditText setupCodeInput;
    protected Button discoverBtn;
    protected Button pushAdminBtn;
    protected boolean discovering;
    protected boolean autoDiscoverTried;
    protected LinearLayout membersList;
    protected long lastMsgId;
    protected String agentHostname = "";

    // 聊天页
    protected TextView chatConnView;
    // 聊天页顶部连接状态大卡片（在线绿/离线橙，点进设置）
    protected LinearLayout connCard;
    protected TextView connDot;
    protected TextView connTitle;
    protected LinearLayout msgList;
    protected ScrollView msgScroll;
    protected EditText msgInput;
    protected boolean chatConnected;
    protected long lastDividerMs;
    /**
     * 一条聊天记录（渲染 + 持久化 + 对账的统一模型）。
     * id>0 为服务端已确认消息；id==0 为本机待发送/失败消息，靠 localId 区分，
     * 重启后从缓存恢复为“发送未确认”可重发，不丢。
     * serverText 是服务端存的原文（语音气泡显示文本带“（点击播放）”后缀，
     * 与服务端 label 不同），轮询对账按 serverText 匹配。
     */
    protected static final class ChatEntry {
        long id;                 // 服务端消息 id，0=未确认
        String localId = "";     // 本机消息唯一 id（UUID）
        String from = "";
        String text = "";        // 气泡显示文本
        String serverText = "";  // 服务端原文（对账匹配用）
        String kind = "";        // ""/text/image/voice/video/file
        String mediaId = "";
        String mediaName = "";
        long unixMs;
        boolean mine;
        String state = "sent";   // sent/sending/failed/local(仅本机预览)
        TextView statusView;     // 仅自己消息的状态行，恢复渲染时重绑
    }
    protected final java.util.List<ChatEntry> chatEntries = new java.util.ArrayList<>();
    /** 已渲染/已对账的服务端 id 集合，去重防重复气泡（游标之外的第二道防线）。 */
    protected final java.util.Set<Long> seenMsgIds = new java.util.HashSet<>();
    // 语音录制：长按输入框录音，松开发送（本地气泡，服务端暂无语音接口）
    protected MediaRecorder recorder;
    protected MediaPlayer player;
    protected File recordFile;
    protected boolean recording;
    protected boolean recordCancelled;
    protected long recordStartMs;
    protected float recordDownY;
    protected static final int REQ_RECORD_AUDIO = 2;
    protected static final int REQ_PICK_IMAGE = 3;
    protected static final int REQ_PICK_FILE = 4;
    protected static final int REQ_CALL_PERMS = 5;
    protected static final long MAX_MEDIA_BYTES = 100L * 1024 * 1024;
    protected AlertDialog callDialog;
    protected TextView callStatusView;
    protected long callStartMs;
    protected boolean callMuted, callSpeaker, callCameraOff;
    // 本次通话邀请的联系人（多人视频勾选结果；为空表示普通语音/视频通话）
    protected final java.util.List<String> callInvitees = new java.util.ArrayList<>();
    // 申请通话权限期间暂存的通话请求，授权后自动继续发起
    protected boolean hasPendingCall;
    protected boolean pendingCallVideo;
    protected final java.util.List<String> pendingCallInvitees = new java.util.ArrayList<>();

    // 家庭页：只显示联系人列表（数据来自小主机 /api/members）
    protected final java.util.List<String> contactNames = new java.util.ArrayList<>();
    protected final java.util.List<String> contactDescs = new java.util.ArrayList<>();
    protected String contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";

    protected LinearLayout chatPage;
    protected LinearLayout familyPage;
    protected LinearLayout filesPage;
    protected ScrollView settingsPage;
    protected final TextView[] navItems = new TextView[5];
    // 聊天引用与搜索
    protected LinearLayout quoteBar;
    protected TextView quoteView;
    protected String quotedName = "";
    protected String quotedBody = "";
    protected LinearLayout searchBar;
    protected EditText searchInput;
    protected final java.util.List<View> recordRows = new java.util.ArrayList<>();
    protected final java.util.List<String> recordTexts = new java.util.ArrayList<>();
    // 文件页
    protected TextView filesStorageView;

    /** Activity 已销毁后丢弃所有 handler 回调，避免对已销毁界面弹框/更新 View。 */
    protected volatile boolean destroyed;
    protected final Handler handler = new Handler(Looper.getMainLooper()) {
        @Override public void handleMessage(android.os.Message msg) {
            if (!destroyed) super.handleMessage(msg);
        }
    };
    protected final ExecutorService io = Executors.newCachedThreadPool();
    /** io 任务统一入口：销毁后/线程池已关闭时静默丢弃，不抛 RejectedExecutionException。 */
    protected void ioExecute(Runnable r) {
        if (destroyed) return;
        try {
            io.execute(r);
        } catch (java.util.concurrent.RejectedExecutionException ignored) {
        }
    }
    /** Activity 是否在前台（onResume 置 true、onPause 置 false），后台不轮询。 */
    protected boolean polling;
    protected boolean pollingMessages;
    // 启动超时检测：点启动后若一直拿不到 /uistatus，报错而不是永远“正在启动…”
    protected long startRequestedAt;
    protected boolean statusReceived;
    protected static final long START_TIMEOUT_MS = 15000;

    protected final Runnable msgPollRunnable = new Runnable() {
        @Override public void run() {
            pollMessages();
            handler.postDelayed(this, 3000);
        }
    };

    protected int dp(int v) {
        return (int) (v * getResources().getDisplayMetrics().density);
    }

    protected TextView text(String s, int sp, int color, boolean bold) {
        TextView t = new TextView(this);
        t.setText(s);
        t.setTextSize(scaledSp(sp));
        t.setTag("elder_scaled"); // 已按长辈模式缩放，styleInputs 不重复放大
        t.setTextColor(color);
        if (bold) t.setTypeface(Typeface.DEFAULT_BOLD);
        t.setLineSpacing(0, 1.3f);
        return t;
    }

    protected GradientDrawable roundBg(int color, int radiusDp) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(color);
        d.setCornerRadius(dp(radiusDp));
        return d;
    }

    protected Button button(String s, int bg, int fg) {
        Button btn = new Button(this);
        btn.setText(s);
        btn.setTextSize(scaledSp(SP_HEAD));
        btn.setTag("elder_scaled");
        btn.setTextColor(fg);
        btn.setBackground(roundBg(bg, RADIUS_BTN));
        btn.setMinHeight(dp(touchDp(TOUCH_MIN)));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(touchDp(56)));
        lp.topMargin = dp(12);
        btn.setLayoutParams(lp);
        return btn;
    }

    protected LinearLayout.LayoutParams matchWrap(int topDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.topMargin = dp(topDp);
        return lp;
    }

    // ---------- 整体布局：内容区 + 底部导航 ----------

    protected TextView pageTitle(String s) {
        TextView t = text(s, SP_TITLE, cText, true);
        t.setPadding(dp(PAD_PAGE), dp(24), dp(PAD_PAGE), dp(8));
        return t;
    }

    // ---------- 聊天页 ----------

    protected int avatarColor(String name) {
        int[] cs = {0xFF07C160, 0xFF3B82F6, 0xFFF59E0B, 0xFFEF4444,
                0xFF8B5CF6, 0xFF06B6D4, 0xFFEC4899};
        return cs[Math.abs((name == null ? "" : name).hashCode()) % cs.length];
    }

    protected TextView avatarView(String name, int sizeDp) {
        String init = name == null || name.isEmpty() ? "家" : name.substring(0, 1);
        TextView a = text(init, 16, Color.WHITE, true);
        a.setGravity(Gravity.CENTER);
        a.setBackground(roundBg(avatarColor(name == null ? "" : name), sizeDp / 2));
        a.setLayoutParams(new LinearLayout.LayoutParams(dp(sizeDp), dp(sizeDp)));
        return a;
    }


    /** 组网地址（100.64/10、*.ts.net、MagicDNS 短名）必须经本机 agent 代理，
        手机系统流量不会自动走用户态 tsnet，直连必然失败。 */
    protected boolean isTailnetHost(String host) {
        if (host == null) return false;
        host = host.toLowerCase(Locale.ROOT);
        if (host.endsWith(".ts.net") || !host.contains(".")) return true;
        String[] parts = host.split("\\.");
        if (parts.length == 4) {
            try {
                int a = Integer.parseInt(parts[0]);
                int b = Integer.parseInt(parts[1]);
                return a == 100 && b >= 64 && b <= 127;
            } catch (NumberFormatException ignored) { }
        }
        return host.startsWith("fd7a:115c:a1e0:");
    }

    /** 打开连接：组网地址走 127.0.0.1:18091 代理且端口纠正为 tailnet 聊天口 8765。 */
    protected HttpURLConnection openConn(String url) throws Exception {
        URL u = new URL(url);
        if (isTailnetHost(u.getHost()) && !"127.0.0.1".equals(u.getHost())
                && !"localhost".equals(u.getHost())) {
            int port = u.getPort();
            if (port == -1 || port == 8766) port = 8765;
            String fixed = u.getProtocol() + "://" + u.getHost() + ":" + port
                    + u.getFile();
            java.net.Proxy proxy = new java.net.Proxy(java.net.Proxy.Type.HTTP,
                    new java.net.InetSocketAddress("127.0.0.1", 18091));
            return (HttpURLConnection) new URL(fixed).openConnection(proxy);
        }
        return (HttpURLConnection) u.openConnection();
    }

    protected String serverBase() {
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        String s = p.getString(KEY_SERVER, "").trim();
        while (s.endsWith("/")) s = s.substring(0, s.length() - 1);
        return s;
    }

    /** 需要 Keystore 加密存储的键：家庭/配对令牌与 AI Key。 */
    protected static boolean isSecretKey(String k) {
        return KEY_FAMILY_TOKEN.equals(k) || KEY_AGENT_TOKEN.equals(k)
                || "ai_api_key".equals(k);
    }

    protected String pref(String k) {
        String v = getSharedPreferences(PREFS, MODE_PRIVATE).getString(k, "");
        if (v == null) return "";
        v = v.trim();
        if (!isSecretKey(k) || v.isEmpty()) return v;
        if (SecretStore.isEncrypted(v)) return SecretStore.decrypt(v).trim();
        // 旧版本明文令牌：读到即迁移加密落盘，本次仍返回明文不影响使用
        try {
            getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                    .putString(k, SecretStore.encrypt(v)).apply();
        } catch (Exception ignored) {
            // Keystore 不可用时保持明文（旧行为），下次读再试迁移
        }
        return v;
    }

    /** 把机密加密后写入 editor；加密失败回退明文保可用（与迁移策略一致）。 */
    protected void putSecret(SharedPreferences.Editor e, String k, String v) {
        String stored = v == null ? "" : v.trim();
        if (!stored.isEmpty()) {
            try {
                stored = SecretStore.encrypt(stored);
            } catch (Exception ignored) {
                // 回退明文：宁可旧行为可用，也不能把令牌写丢导致反复重新加入
            }
        }
        e.putString(k, stored);
    }

    /** 地址规范化：去首尾空白与尾斜杠，与 serverBase() 的读法一致。 */
    private static String normalizeServerAddr(String raw) {
        String s = raw == null ? "" : raw.trim();
        while (s.endsWith("/")) s = s.substring(0, s.length() - 1);
        return s;
    }

    /**
     * 保存家庭服务器地址的唯一入口。地址与旧值不同（规范化后比较）时，
     * 旧主机的 family/agent 令牌必须一并清掉，否则轮询等请求会把旧令牌
     * 带到新主机；同时清与旧服务器绑定的内存状态（消息游标、联系人列表、
     * 令牌输入框残留）。名字、AI 设置、ts_control_url 与服务器无关，不清。
     * 地址相同则只保存、不清任何状态。返回是否清除了旧令牌（需重新加入家庭）。
     */
    protected boolean saveServerAddress(String raw) {
        String next = normalizeServerAddr(raw);
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        String prev = normalizeServerAddr(p.getString(KEY_SERVER, ""));
        SharedPreferences.Editor e = p.edit().putString(KEY_SERVER, next);
        boolean changed = !next.equals(prev);
        boolean clearedTokens = false;
        if (changed) {
            clearedTokens = !pref(KEY_FAMILY_TOKEN).isEmpty()
                    || !pref(KEY_AGENT_TOKEN).isEmpty();
            e.remove(KEY_FAMILY_TOKEN).remove(KEY_AGENT_TOKEN);
        }
        e.apply();
        if (changed) {
            // 旧服务器的游标/气泡/缓存一并清掉，否则新服务器消息会与旧气泡混排、
            // 游标还会跳过新服务器 id 较小的消息
            clearChatState();
            contactNames.clear();
            contactDescs.clear();
            contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
            if (tokenInput != null) tokenInput.setText("");
            renderContacts();
        }
        return clearedTokens;
    }

    protected String normalizeServerUrl(String raw) {
        String s = raw == null ? "" : raw.trim();
        while (s.endsWith("/")) s = s.substring(0, s.length() - 1);
        if (s.isEmpty()) return "";
        if (!s.startsWith("http://") && !s.startsWith("https://")) {
            s = "http://" + s;
            // 仅输入裸 IP / 主机名且未带端口时，默认补 :8766 聊天端口
            String auth = s.substring("http://".length());
            if (!auth.contains("/") && !auth.contains(":")) {
                s = s + (isTailnetHost(auth) ? ":8765" : ":8766");
            }
        }
        return s;
    }

    protected void authHeaders(HttpURLConnection c) {
        String ft = pref(KEY_FAMILY_TOKEN);
        if (!ft.isEmpty()) c.setRequestProperty("X-Family-Token", ft);
        String at = pref(KEY_AGENT_TOKEN);
        if (!at.isEmpty()) c.setRequestProperty("X-Agent-Token", at);
    }

    protected String httpGet(String url) throws Exception {
        HttpURLConnection c = openConn(url);
        try {
            c.setConnectTimeout(8000); c.setReadTimeout(8000);
            authHeaders(c);
            int code = c.getResponseCode();
            java.io.InputStream in = code >= 200 && code < 300
                    ? c.getInputStream() : c.getErrorStream();
            String body = in == null ? ""
                    : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
            if (code < 200 || code >= 300) throw new Exception("http " + code);
            return body;
        } finally {
            c.disconnect();
        }
    }

    /** 轮询拉取新消息并显示（每 3 秒）。 */
    protected boolean httpOk(String url) {
        try {
            HttpURLConnection c = openConn(url);
            try {
                c.setConnectTimeout(6000);
                c.setReadTimeout(6000);
                authHeaders(c);
                return c.getResponseCode() == 200;
            } finally {
                c.disconnect();
            }
        } catch (Exception e) {
            return false;
        }
    }

    protected String snippet(String body) {
        String one = (body == null ? "" : body).replace("\n", " ");
        return one.length() > 60 ? one.substring(0, 60) + "…" : one;
    }

    protected LinearLayout card() {
        LinearLayout c = new LinearLayout(this);
        c.setOrientation(LinearLayout.VERTICAL);
        c.setBackground(roundBg(cCard, RADIUS_CARD));
        c.setPadding(dp(18), dp(16), dp(18), dp(16));
        LinearLayout.LayoutParams lp = matchWrap(12);
        lp.leftMargin = dp(PAD_PAGE);
        lp.rightMargin = dp(PAD_PAGE);
        c.setLayoutParams(lp);
        return c;
    }

    protected String joinedLabel(String joined) {
        if (joined == null || joined.length() < 10) return "已加入家庭";
        return joined.substring(0, 10) + " 加入";
    }

    // ---------- 设置页（原 agent 功能） ----------

    protected TextView sectionTitle(String s) {
        TextView t = text(s, 15, cSub, true);
        t.setPadding(dp(4), dp(26), 0, dp(4));
        return t;
    }

    /** 限 4MB 读响应并关流（调用方读完都不再用该流）。 */
    protected static byte[] readAllBytesCompat(java.io.InputStream in) throws java.io.IOException {
        try {
            java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
            byte[] buf = new byte[8192]; int n;
            while ((n = in.read(buf)) != -1) {
                out.write(buf, 0, n);
                if (out.size() > 4 * 1024 * 1024) throw new java.io.IOException("response too large");
            }
            return out.toByteArray();
        } finally {
            try { in.close(); } catch (Exception ignored) { }
        }
    }

    /**
     * 自动查找小主机：先 UDP 广播（8767）收集约 2 秒，无结果再扫描本机 /24 网段的
     * :8766/api/discover。找到后弹确认框，用户核对确认才保存，0 台提示检查 WiFi。
     */
}
