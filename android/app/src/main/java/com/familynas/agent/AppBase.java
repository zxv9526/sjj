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
    protected abstract void startCall(boolean v);
    protected abstract void pollCallInbox();
    protected abstract String mySenderName();
    protected abstract void setChatConn(boolean ok,String msg);
    protected abstract void addSystemMsg(String msg);
    protected abstract void showPage(int idx);
    protected abstract void openPhotos();
    protected abstract void openBackup();
    protected abstract void renderContacts();
    protected abstract void clearChatState();
    protected abstract void renderEntry(ChatEntry e, Runnable onBubbleClick);
    protected abstract void persistChatCache();
    protected abstract void trimChatEntries();
    protected static final String PREFS = "family_nas";
    protected static final String KEY_SERVER = "chat_server";
    // 双地址：同一台小主机的局域网地址与组网(tailnet)地址分别保存，
    // KEY_SERVER 是当前生效地址；只有经 hostname 验证为同一台时才保留
    // 备用地址并允许自动回退，避免把令牌发给另一台机器。
    protected static final String KEY_SERVER_LAN = "chat_server_lan";
    protected static final String KEY_SERVER_TAILNET = "chat_server_tailnet";
    protected static final String KEY_SERVER_HOSTNAME = "chat_server_hostname";
    // 小主机身份公钥指纹（SHA256 hex）：双地址同机验证以验签为准，
    // hostname 只是展示名，仿冒同名机器没有私钥签不出 nonce。
    protected static final String KEY_SERVER_IDENTITY = "chat_server_identity";
    protected static final String KEY_NAME = "chat_name";
    // 本机成员 id（服务端加入家庭/消息回执里给了才保存）：判断“我的消息”
    // 只认成员 id，不认名字相等（同名/配对令牌冒名都会误判）。
    // 换服务器时随令牌一并清除，见 saveServerAddress。
    protected static final String KEY_MEMBER_ID = "member_id";
    protected static final String KEY_FAMILY_TOKEN = "family_token";
    protected static final String KEY_AGENT_TOKEN = "agent_token";

    // 主色：Muse 风蓝色（常量名 GREEN 为历史命名，保留避免全仓改名；
    // 实际色值已是蓝，按钮/链接/选中态统一走它）
    protected static final int GREEN = 0xFF2F7CF6;
    protected static final int DARK = 0xFF111111;
    protected static final int GRAY = 0xFF8A8A8E;
    protected static final int BG = Color.WHITE;

    // ---- 主题变量（跟随系统深色模式，initTheme 在建界面前赋值）----
    protected boolean darkMode;
    protected int cBg = BG;              // 页面背景
    protected int cCard = 0xFFF2F2F4;   // 浅灰卡片（顶栏/导航用 cBg 白底）
    protected int cText = DARK;          // 主文字
    protected int cSub = GRAY;           // 次要文字
    protected int cDivider = 0xFFEEEEEE; // 分割线/进度条底
    protected int cInput = 0xFFF2F2F4;  // 输入框底（浅灰胶囊）
    protected int cChatBg = Color.WHITE; // 聊天/AI 页背景（纯白）
    protected int cDanger = 0xFFB00020;  // 错误/断线
    protected int cNavSel = 0xFFDCEBFF;  // 导航选中胶囊底（浅蓝）
    protected int cBubbleMine = 0xFFD6E9FF;  // 自己气泡（浅蓝）
    protected int cBubbleOther = 0xFFF0F0F2; // 对方气泡（浅灰）
    protected int cPill = 0xFFF2F2F4;        // 胶囊输入框/快捷按钮底

    /** 按系统 uiMode 初始化主题色。系统切换深色会重建 Activity（manifest 未声明
        uiMode configChanges），重建时重新走这里，五页统一用变量不硬编码白底。 */
    protected void initTheme() {
        int mode = getResources().getConfiguration().uiMode
                & android.content.res.Configuration.UI_MODE_NIGHT_MASK;
        darkMode = mode == android.content.res.Configuration.UI_MODE_NIGHT_YES;
        if (darkMode) {
            cBg = 0xFF000000; cCard = 0xFF1C1C1E; cText = 0xFFF2F2F2;
            cSub = 0xFF98989E; cDivider = 0xFF2C2C2E; cInput = 0xFF1C1C1E;
            cChatBg = 0xFF000000; cDanger = 0xFFFF6B6B; cNavSel = 0xFF12365E;
            cBubbleMine = 0xFF1D4E89; cBubbleOther = 0xFF2C2C2E;
            cPill = 0xFF1C1C1E;
        } else {
            // Muse 风：纯白底 + 浅灰卡片/气泡 + 浅蓝自己气泡，少边框
            cBg = BG; cCard = 0xFFF2F2F4; cText = DARK; cSub = GRAY;
            cDivider = 0xFFEEEEEE; cInput = 0xFFF2F2F4; cChatBg = Color.WHITE;
            cDanger = 0xFFB00020; cNavSel = 0xFFDCEBFF;
            cBubbleMine = 0xFFD6E9FF; cBubbleOther = 0xFFF0F0F2;
            cPill = 0xFFF2F2F4;
        }
    }

    // ---- 字号三档 / 间距 / 圆角 / 触控统一常量 ----
    protected static final int SP_TITLE = 26;   // 页标题
    protected static final int SP_HEAD = 18;    // 卡片标题/按钮/导航
    protected static final int SP_BODY = 17;    // 正文/输入（大字清晰）
    protected static final int SP_SUB = 14;     // 辅助说明
    protected static final int PAD_PAGE = 20;
    protected static final int RADIUS_CARD = 24;  // 大圆角卡片
    protected static final int RADIUS_BTN = 24;   // 胶囊按钮
    protected static final int RADIUS_INPUT = 24; // 胶囊输入框
    protected static final int RADIUS_BUBBLE = 24; // 聊天气泡
    protected static final int TOUCH_MIN = 48;  // 最小触控高度 dp

    // 字体：字号维持现状，整体改粗一点看得清——正文 medium、标题/按钮 bold。
    protected static final Typeface FONT_MEDIUM =
            Typeface.create("sans-serif-medium", Typeface.NORMAL);

    // 当前页与聊天未读（底部导航角标；轮询收到家人新消息且不在聊天页时累加）
    protected int currentPage;
    protected int unreadCount;
    protected TextView navBadge;
    protected TextView connBanner;
    // 连接状态（状态卡与断线横幅共用一份，横幅只在非聊天页显示，避免与状态卡重复）
    protected boolean connOk;
    protected String connLabel = "";

    /** 断线横幅可见性：未连接且不在聊天页才显示（聊天页已有连接状态卡）。 */
    protected void updateConnBanner() {
        if (connBanner == null) return;
        if (connOk || currentPage == 0) {
            connBanner.setVisibility(View.GONE);
        } else {
            connBanner.setText("⚠ " + connLabel + "（点这里去设置）");
            connBanner.setVisibility(View.VISIBLE);
        }
    }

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
                    LinearLayout.LayoutParams.WRAP_CONTENT, dp(TOUCH_MIN));
            lp.topMargin = dp(16);
            b.setLayoutParams(lp);
            b.setPadding(dp(28), 0, dp(28), 0);
            b.setOnClickListener(v -> action.run());
            col.addView(b);
        }
        return col;
    }

    /** 深色模式下输入框文字/提示色统一（建完界面后遍历一次）；
        顺带把未走 text()/button() 的内联文字/按钮/输入框字体加粗
        （已是 bold 的保留，其余 medium），字号不动。 */
    protected void styleInputs(View v) {
        if (v instanceof EditText) {
            EditText et = (EditText) v;
            et.setTextColor(cText);
            et.setHintTextColor(cSub);
        }
        if (v instanceof TextView) {
            TextView tv = (TextView) v;
            Typeface tf = tv.getTypeface();
            if (tf == null || !tf.isBold()) tv.setTypeface(FONT_MEDIUM);
        }
        if (v instanceof android.view.ViewGroup) {
            android.view.ViewGroup g = (android.view.ViewGroup) v;
            for (int i = 0; i < g.getChildCount(); i++) styleInputs(g.getChildAt(i));
        }
    }

    /**
     * 失败统一出口：一句话原因 +「再试一次」+「找客服帮忙」。
     * 找客服把脱敏失败信息（哪一步、什么错误、时间，不含令牌/机密）
     * 复制到剪贴板，客户粘贴发给客服/家人即可，不用自己描述技术细节。
     * retry 为空时不显示重试按钮（如还没连接小主机时先去设置）。
     */
    protected void showFailureHelp(String what, String detail, Runnable retry) {
        String msg = (detail == null || detail.isEmpty())
                ? "没成功，请再试一次；还不行就点「找客服帮忙」。"
                : detail;
        AlertDialog.Builder b = new AlertDialog.Builder(this)
                .setTitle(what + "没成功")
                .setMessage(msg)
                .setNegativeButton("关闭", null)
                .setNeutralButton("找客服帮忙", (d, w) -> {
                    String info = "求助：" + what + "失败\n原因：" + msg
                            + "\n时间：" + new SimpleDateFormat(
                                    "yyyy-MM-dd HH:mm", Locale.CHINA)
                                    .format(new Date());
                    ClipboardManager cm = getSystemService(ClipboardManager.class);
                    if (cm != null) {
                        cm.setPrimaryClip(ClipData.newPlainText("求助信息", info));
                    }
                    Toast.makeText(this,
                            "求助信息已复制，粘贴发给客服或家人即可",
                            Toast.LENGTH_LONG).show();
                });
        if (retry != null) {
            b.setPositiveButton("再试一次", (d, w) -> retry.run());
        }
        b.show();
    }

    // 设置页
    protected TextView statusView;
    protected Button startStopBtn;
    protected EditText serverInput;
    protected TextView dualAddrView;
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
    // 组网对端自动识别防重叠：同一地址验证中/已处理过就不再重复处理；
    // hostname 新验证成功时清掉，允许重新识别备用地址
    protected String autoPickTriedAddr = "";
    // 已验证但不适用（与当前小主机对不上）的对端地址集合，避免每轮重复验证同一批；
    // 验证失败（连不上/验签不过）不进集合，下一轮状态轮询还会重试。
    protected final java.util.Set<String> autoPickTriedAddrs =
            new java.util.HashSet<>();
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
    protected LinearLayout connActionRow; // 未连接时的重试/找客服出口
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
        String clientMsgId = ""; // 发送幂等 id：首次发送生成、重发复用同一值，
                                 // 服务端按此去重后重发不再产生重复消息
        String memberId = "";    // 发送者成员 id（服务端给了才有，判“我的”用）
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
    // 通话权限请求码在 CallModule（REQ_CALL_PERMS）
    protected static final long MAX_MEDIA_BYTES = 100L * 1024 * 1024;
    protected AlertDialog callDialog;
    // 本次通话预览勾选的联系人（多人视频；为空表示普通语音/视频预览）
    protected final java.util.List<String> callInvitees = new java.util.ArrayList<>();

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
    protected TextView searchHitsView; // 搜索命中数（不覆盖状态卡副标题）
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
            pollCallInbox();
            // 前台 3 秒；退到后台（进程还活着时）降为 30 秒轮询，
            // 新消息发系统通知。进程被系统杀掉后无法轮询，不假装能收。
            handler.postDelayed(this, polling ? 3000 : 30000);
        }
    };

    protected int dp(int v) {
        return (int) (v * getResources().getDisplayMetrics().density);
    }

    protected TextView text(String s, int sp, int color, boolean bold) {
        TextView t = new TextView(this);
        t.setText(s);
        t.setTextSize(sp);
        t.setTextColor(color);
        t.setTypeface(bold ? Typeface.DEFAULT_BOLD : FONT_MEDIUM);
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
        btn.setTextSize(SP_HEAD);
        btn.setTypeface(Typeface.DEFAULT_BOLD);
        btn.setTextColor(fg);
        btn.setBackground(roundBg(bg, RADIUS_BTN));
        btn.setMinHeight(dp(TOUCH_MIN));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(56));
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
        int[] cs = {0xFF2F7CF6, 0xFF5B8DEF, 0xFFF59E0B, 0xFFEF4444,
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

    private String storedAddr(String key) {
        return normalizeServerAddr(
                getSharedPreferences(PREFS, MODE_PRIVATE).getString(key, ""));
    }

    /** 地址是否组网(tailnet)地址：100.64/10、*.ts.net、MagicDNS 短名。 */
    protected boolean isTailnetAddr(String addr) {
        try {
            String host = new URL(normalizeServerAddr(addr)).getHost();
            return host != null && isTailnetHost(host)
                    && !"127.0.0.1".equals(host) && !"localhost".equals(host);
        } catch (Exception e) {
            return false;
        }
    }

    /**
     * 当前小主机的候选地址（尝试顺序）：当前生效地址在前，
     * 已验证为同一台的备用地址（局域网/组网另一个）在后。
     * 备用地址只在 hostname 验证一致时写入槽位（见 saveServerAddress /
     * rememberAlternateAddress），未验证的地址不会成为回退目标，
     * 因此回退请求带令牌也不会发给别的机器。
     */
    protected java.util.List<String> serverCandidates() {
        java.util.List<String> out = new java.util.ArrayList<>();
        String active = serverBase();
        if (!active.isEmpty()) out.add(active);
        for (String slot : new String[]{KEY_SERVER_LAN, KEY_SERVER_TAILNET}) {
            String v = storedAddr(slot);
            if (!v.isEmpty() && !out.contains(v)) out.add(v);
        }
        return out;
    }

    /** base 是否当前小主机的任一已知地址（双地址切换后旧请求结果仍有效）。 */
    protected boolean isKnownServerBase(String base) {
        return base != null && serverCandidates().contains(normalizeServerAddr(base));
    }

    /**
     * 回退成功后把生效地址切到能通的那个（同机双地址，不清令牌/聊天），
     * 后续请求直接走通路，不必每轮先等旧地址超时。
     */
    protected void promoteServerAddress(String addr) {
        String next = normalizeServerAddr(addr);
        if (next.isEmpty() || next.equals(serverBase())
                || !isKnownServerBase(next)) return;
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString(KEY_SERVER, next).apply();
        handler.post(() -> {
            if (serverInput != null) serverInput.setText(next);
            updateDualAddrView();
        });
    }

    /** 设置页双地址状态行：让用户看得见存了哪两个地址、当前用哪个。 */
    protected void updateDualAddrView() {
        if (dualAddrView == null) return;
        String lan = storedAddr(KEY_SERVER_LAN);
        String tail = storedAddr(KEY_SERVER_TAILNET);
        String active = serverBase();
        if (lan.isEmpty() && tail.isEmpty()) {
            dualAddrView.setText(active.isEmpty() ? ""
                    : "当前地址：" + active
                    + "（自动查找/组网验证到同一台小主机后，会同时保存局域网+组网双地址并自动切换）");
            return;
        }
        StringBuilder b = new StringBuilder("已保存双地址，当前用 ")
                .append(active.isEmpty() ? "（未选）" : active)
                .append("，连不上自动切换：");
        if (!lan.isEmpty()) b.append("\n局域网 ").append(lan);
        if (!tail.isEmpty()) b.append("\n组网 ").append(tail);
        dualAddrView.setText(b.toString());
    }

    /**
     * 把已验证的备用地址存入对应槽位（不切换当前生效地址、不清令牌）。
     * 仅当 hostname 与已保存小主机一致时才存；无当前地址时不存
     * （那种情况走 saveServerAddress 直接设为生效地址）。
     * 返回是否已保存（或本来就已保存）。
     */
    /** 随机 nonce（身份验签挑战），每次验证现生成防重放。 */
    protected static String identityNonce() {
        byte[] b = new byte[16];
        new java.security.SecureRandom().nextBytes(b);
        StringBuilder sb = new StringBuilder();
        for (byte v : b) sb.append(String.format("%02x", v));
        return sb.toString();
    }

    /**
     * 验 /api/discover?nonce= 回复的身份签名（ECDSA P-256）：
     * 公钥指纹与回复自报一致、且签名对 payload
     * "nonce|hostname|chat_port|configured|current_system"
     * （configured 为 true/false，current_system 可为空串）验证通过，
     * 才返回指纹；任一不符返回空串（fail-closed，不认同一台）。
     * 签名把端口/配置状态/当前系统一并绑定，中间人改这些字段验签即失败。
     * 服务端须同步按同一 payload 签名，旧服务端签名验不过（不降级认旧格式）。
     */
    protected static String verifyIdentity(JSONObject o, String nonce) {
        try {
            String host = o.optString("hostname").trim();
            String pubB64 = o.optString("identity_pubkey").trim();
            String fp = o.optString("identity_fingerprint").trim();
            String sigB64 = o.optString("identity_sig").trim();
            if (host.isEmpty() || pubB64.isEmpty() || fp.isEmpty()
                    || sigB64.isEmpty() || nonce == null || nonce.isEmpty()) return "";
            byte[] pub = android.util.Base64.decode(pubB64, android.util.Base64.DEFAULT);
            if (pub.length != 65 || pub[0] != 4) return "";
            byte[] digest = java.security.MessageDigest.getInstance("SHA-256").digest(pub);
            StringBuilder hex = new StringBuilder();
            for (byte v : digest) hex.append(String.format("%02x", v));
            if (!hex.toString().equals(fp)) return "";
            java.math.BigInteger x = new java.math.BigInteger(1,
                    java.util.Arrays.copyOfRange(pub, 1, 33));
            java.math.BigInteger y = new java.math.BigInteger(1,
                    java.util.Arrays.copyOfRange(pub, 33, 65));
            java.security.AlgorithmParameters params =
                    java.security.AlgorithmParameters.getInstance("EC");
            params.init(new java.security.spec.ECGenParameterSpec("secp256r1"));
            java.security.spec.ECParameterSpec ecSpec =
                    params.getParameterSpec(java.security.spec.ECParameterSpec.class);
            java.security.PublicKey key = java.security.KeyFactory.getInstance("EC")
                    .generatePublic(new java.security.spec.ECPublicKeySpec(
                            new java.security.spec.ECPoint(x, y), ecSpec));
            java.security.Signature sig = java.security.Signature.getInstance("SHA256withECDSA");
            sig.initVerify(key);
            String echoedNonce = o.optString("nonce").trim();
            if (!echoedNonce.isEmpty() && !echoedNonce.equals(nonce)) return "";
            String payload = nonce + "|" + host + "|"
                    + o.optInt("chat_port", 0) + "|"
                    + o.optBoolean("configured") + "|"
                    + o.optString("current_system").trim();
            sig.update(payload.getBytes(StandardCharsets.UTF_8));
            return sig.verify(android.util.Base64.decode(sigB64,
                    android.util.Base64.DEFAULT)) ? fp : "";
        } catch (Exception e) {
            return "";
        }
    }

    protected boolean rememberAlternateAddress(String raw, String verifiedHostname) {
        return rememberAlternateAddress(raw, verifiedHostname, "");
    }

    /**
     * 带身份指纹的备用地址保存：已保存指纹时必须一致（hostname
     * 相同但指纹不同 = 仿冒/换机，拒绝）；尚无指纹（旧版本升级）
     * 时只接受带验签指纹的地址并学习指纹，无指纹一律不存备用。
     */
    protected boolean rememberAlternateAddress(String raw, String verifiedHostname,
                                               String verifiedFingerprint) {
        String addr = normalizeServerAddr(raw);
        String host = verifiedHostname == null ? "" : verifiedHostname.trim();
        if (addr.isEmpty() || host.isEmpty() || serverBase().isEmpty()) return false;
        String known = storedAddr(KEY_SERVER_HOSTNAME);
        if (!host.equals(known)) return false;
        String fp = verifiedFingerprint == null ? "" : verifiedFingerprint.trim();
        String knownFp = storedAddr(KEY_SERVER_IDENTITY);
        if (fp.isEmpty()) return false; // 无验签指纹不存备用（防仿冒 hostname）
        if (!knownFp.isEmpty() && !fp.equals(knownFp)) return false;
        String slot = isTailnetAddr(addr) ? KEY_SERVER_TAILNET : KEY_SERVER_LAN;
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString(slot, addr)
                .putString(KEY_SERVER_IDENTITY, fp).apply();
        handler.post(this::updateDualAddrView);
        return true;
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
     * 保存家庭服务器地址的唯一入口（无 hostname 验证的手动保存等）。
     * 见带 verifiedHostname 的重载。
     */
    protected boolean saveServerAddress(String raw) {
        return saveServerAddress(raw, null);
    }

    /**
     * 保存家庭服务器地址。
     * - 地址不变：只保存，不清任何状态（带验证 hostname 时补记 hostname/槽位）。
     * - 切到已保存的双地址之一，或 verifiedHostname 与已保存小主机一致
     *   （同一台的局域网/组网另一地址）：只切生效地址并更新对应槽位，
     *   不清令牌、不清聊天——在家用局域网、出门用组网是同一台机器。
     * - 换到另一台/未验证的新地址：旧主机的 family/agent 令牌一并清掉
     *   （否则请求会把旧令牌带到新主机），同时清消息游标/联系人/令牌
     *   输入框残留与旧双地址槽位。名字、AI 设置、ts_control_url 不清。
     * 返回是否清除了旧令牌（需重新加入家庭）。
     */
    protected boolean saveServerAddress(String raw, String verifiedHostname) {
        return saveServerAddress(raw, verifiedHostname, "");
    }

    protected boolean saveServerAddress(String raw, String verifiedHostname,
                                        String verifiedFingerprint) {
        String next = normalizeServerAddr(raw);
        String vhost = verifiedHostname == null ? "" : verifiedHostname.trim();
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        String prev = normalizeServerAddr(p.getString(KEY_SERVER, ""));
        String lan = storedAddr(KEY_SERVER_LAN);
        String tail = storedAddr(KEY_SERVER_TAILNET);
        String knownHost = storedAddr(KEY_SERVER_HOSTNAME);
        boolean changed = !next.equals(prev);
        String vfp = verifiedFingerprint == null ? "" : verifiedFingerprint.trim();
        String knownFp = storedAddr(KEY_SERVER_IDENTITY);
        // 身份 fail-closed（第二道防线，NetModule 发现路径已先拦）：
        // 带“已验证 hostname”来保存、却拿不出验签指纹、且名字与已保存
        // 小主机相同 —— 这正是无签名同名仿冒机器的形状。直接拒绝：
        // 不保存新地址、不清令牌、不动聊天，现有连接原样保留。
        // 手动保存不带 vhost（用户显式操作），不受此守卫影响。
        if (!vhost.isEmpty() && vfp.isEmpty() && !prev.isEmpty()
                && vhost.equals(knownHost)) {
            return false;
        }
        // 身份指纹已保存时，hostname 相同但指纹不同不算同一台
        // （仿冒同名/换机），走换机清令牌路径；无指纹的手动保存
        // 保持旧行为（用户显式操作），但不覆盖已保存指纹。
        boolean identityMismatch = !vfp.isEmpty() && !knownFp.isEmpty()
                && !vfp.equals(knownFp);
        // 指纹一致即同一台（改了 hostname 也算），不清令牌；
        // hostname 一致但无指纹时只有在从未保存过指纹（旧版本升级、
        // 尚未学习身份）才按同一台处理，已有指纹时无签名不认同一台。
        boolean sameHost = !identityMismatch && !next.isEmpty()
                && (!changed || prev.isEmpty()
                || next.equals(lan) || next.equals(tail)
                || (!vfp.isEmpty() && vfp.equals(knownFp))
                || (!vhost.isEmpty() && vhost.equals(knownHost)
                        && knownFp.isEmpty()));
        SharedPreferences.Editor e = p.edit().putString(KEY_SERVER, next);
        boolean clearedTokens = false;
        if (!sameHost) {
            clearedTokens = !pref(KEY_FAMILY_TOKEN).isEmpty()
                    || !pref(KEY_AGENT_TOKEN).isEmpty();
            e.remove(KEY_FAMILY_TOKEN).remove(KEY_AGENT_TOKEN)
                    .remove(KEY_MEMBER_ID);
            // 旧主机的备用地址与 hostname 一并作废，防止日后回退到旧机器
            e.remove(KEY_SERVER_LAN).remove(KEY_SERVER_TAILNET)
                    .remove(KEY_SERVER_HOSTNAME).remove(KEY_SERVER_IDENTITY);
            lan = tail = "";
        }
        if (!next.isEmpty()) {
            // 当前地址记入对应槽位；同机切换时另一槽位保留作备用
            e.putString(isTailnetAddr(next)
                    ? KEY_SERVER_TAILNET : KEY_SERVER_LAN, next);
        }
        if (!vhost.isEmpty() && (sameHost || prev.isEmpty() || !changed)) {
            e.putString(KEY_SERVER_HOSTNAME, vhost);
        } else if (!sameHost && !vhost.isEmpty()) {
            // 换到一台已验证的新主机：记下它的 hostname，
            // 之后它的另一地址（局域网/组网）验证一致即可作备用
            e.putString(KEY_SERVER_HOSTNAME, vhost);
        }
        if (!vfp.isEmpty()) e.putString(KEY_SERVER_IDENTITY, vfp);
        e.apply();
        if (!vhost.isEmpty()) { autoPickTriedAddr = ""; autoPickTriedAddrs.clear(); }
        if (changed && !sameHost) {
            // 旧服务器的游标/气泡/缓存一并清掉，否则新服务器消息会与旧气泡混排、
            // 游标还会跳过新服务器 id 较小的消息
            clearChatState();
            contactNames.clear();
            contactDescs.clear();
            contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
            if (tokenInput != null) tokenInput.setText("");
            renderContacts();
        }
        updateDualAddrView();
        return clearedTokens;
    }

    protected String normalizeServerUrl(String raw) {
        String s = raw == null ? "" : raw.trim();
        // 去尾斜杠，但不能把 "http://" 的斜杠去掉变成 "http:" 再被
        // 误补成 http://http: 这种假地址蒙混过校验
        while (s.endsWith("/") && !s.endsWith("://")) {
            s = s.substring(0, s.length() - 1);
        }
        if (s.isEmpty()) return "";
        String lower = s.toLowerCase(Locale.ROOT);
        if (lower.startsWith("http://") || lower.startsWith("https://")) {
            // scheme 统一小写（HTTP://... 也认），主机部分原样保留
            int i = s.indexOf("://");
            return s.substring(0, i).toLowerCase(Locale.ROOT) + s.substring(i);
        }
        if (s.contains("://")) {
            // ftp:// 等其它 scheme 原样返回，交给 validateServerAddr 拒绝，
            // 不要在前面再拼一个 http:// 把它伪装成合法地址
            return s;
        }
        s = "http://" + s;
        // 仅输入裸 IP / 主机名且未带端口时，默认补 :8766 聊天端口
        String auth = s.substring("http://".length());
        if (!auth.contains("/") && !auth.contains(":")) {
            s = s + (isTailnetHost(auth) ? ":8765" : ":8766");
        }
        return s;
    }

    /**
     * 手动填写的服务器地址格式校验（normalizeServerUrl 之后调用）。
     * 合法返回空串，非法返回给用户看的原因。只验格式不探活：
     * 手动填写是用户显式操作（旧版本小主机无身份签名时靠它兜底），
     * 身份 fail-closed 只管自动发现路径。
     * 地址必须是 http(s)://主机[:端口] 的源站形式：带路径/参数/账号
     * 的地址拼接口路径必错，保存前就拦下，免得保存后清了令牌才发现连不上。
     */
    protected static String validateServerAddr(String normalized) {
        String s = normalized == null ? "" : normalized.trim();
        if (s.isEmpty()) return "地址为空";
        for (int i = 0; i < s.length(); i++) {
            char ch = s.charAt(i);
            if (ch <= ' ' || ch == 0x7f) return "地址里不能有空格";
        }
        URL u;
        try {
            u = new URL(s);
        } catch (Exception e) {
            return "地址格式不对，应如 http://192.168.1.10:8766";
        }
        if (!"http".equals(u.getProtocol()) && !"https".equals(u.getProtocol())) {
            return "地址应以 http:// 或 https:// 开头";
        }
        if (u.getUserInfo() != null) return "地址里不要带账号密码";
        String path = u.getPath() == null ? "" : u.getPath();
        if (!path.isEmpty() && !"/".equals(path)) {
            return "地址不要带后面的路径，只填到端口为止";
        }
        if (u.getQuery() != null || u.getRef() != null) {
            return "地址不要带 ? 后面的参数";
        }
        int port = u.getPort();
        if (port != -1 && (port < 1 || port > 65535)) {
            return "端口应在 1-65535 之间";
        }
        String host = u.getHost() == null ? "" : u.getHost();
        if (host.isEmpty()) return "地址里缺少小主机 IP 或主机名";
        if (host.contains(":")) return ""; // IPv6 字面量（URL 已解析过）
        // 主机名/IP：点分标签，每段字母数字与连字符/下划线，不以点或连字符开头结尾
        for (String label : host.split("\\.", -1)) {
            if (label.isEmpty() || label.startsWith("-")
                    || label.endsWith("-")) {
                return "主机名/IP 格式不对：" + host;
            }
            for (int i = 0; i < label.length(); i++) {
                char ch = label.charAt(i);
                boolean ok = (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
                        || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_';
                if (!ok) return "主机名/IP 里有不支持的字符：" + host;
            }
        }
        return "";
    }

    /**
     * 按接口最小权限带令牌，不再每请求双令牌全带：
     * - 聊天/文件/媒体/成员列表（成员令牌即可）：只带 X-Family-Token；
     *   还没加入家庭（无成员令牌）时才退到配对令牌，机主未加入也能用。
     *   成员令牌失效时不再靠配对令牌兜底蒙混，服务端回 401，
     *   界面按 401 文案引导重新加入（见 connErrorLabel）。
     * - 整机控制类（/system/*、/phone/*、/api/admin/*、加入家庭的
     *   POST /api/members）：只带 X-Agent-Token，不带成员令牌。
     * - /health、/api/discover 与未知路径：不带任何令牌。
     * 配对令牌是整机控制凭证，少出现在一个请求里就少一处泄露面
     * （日志、代理、明文局域网抓包都只暴露当次需要的那个）。
     */
    protected void authHeaders(HttpURLConnection c) {
        String path = "";
        try {
            path = c.getURL().getPath();
        } catch (Exception ignored) {
        }
        if (path == null) path = "";
        String method = c.getRequestMethod();
        boolean agentOnly = path.startsWith("/system/")
                || path.startsWith("/phone/")
                || path.startsWith("/api/admin/")
                || ("/api/members".equals(path) && !"GET".equals(method));
        boolean familyOk = path.equals("/api/messages")
                || path.equals("/api/calls") || path.startsWith("/api/calls/")
                || path.equals("/api/members")
                || path.equals("/api/media") || path.startsWith("/api/media/")
                || path.equals("/api/files") || path.startsWith("/api/files/");
        if (agentOnly) {
            String at = pref(KEY_AGENT_TOKEN);
            if (!at.isEmpty()) c.setRequestProperty("X-Agent-Token", at);
        } else if (familyOk) {
            String ft = pref(KEY_FAMILY_TOKEN);
            if (!ft.isEmpty()) {
                c.setRequestProperty("X-Family-Token", ft);
            } else {
                String at = pref(KEY_AGENT_TOKEN);
                if (!at.isEmpty()) c.setRequestProperty("X-Agent-Token", at);
            }
        }
        // 其余路径（探活/发现/未知）不带令牌
    }

    /** HTTP 状态错误（服务端有答复）：与连接层 IOException 区分，
        401/403 是“在线但没通过验证”，不是断网，文案必须分开。 */
    protected static final class HttpStatusException extends Exception {
        final int code;
        HttpStatusException(int code) {
            super("http " + code);
            this.code = code;
        }
    }

    /** 从异常里取 HTTP 状态码；连接层失败/其它异常返回 -1。 */
    protected static int httpStatusOf(Exception e) {
        return e instanceof HttpStatusException
                ? ((HttpStatusException) e).code : -1;
    }

    /**
     * 连接失败文案分类：401（令牌不对/未加入）、403（被拒绝/暂停）、
     * 其它状态码、连接层失败（断网/关机）四种说法分开，
     * 不再一律“未连接，请确认已开机”误导用户去查电源。
     */
    protected String connErrorLabel(Exception e) {
        return connErrorLabel(httpStatusOf(e));
    }

    protected String connErrorLabel(int httpCode) {
        if (httpCode == 401) {
            boolean joined = !pref(KEY_FAMILY_TOKEN).isEmpty()
                    || !pref(KEY_AGENT_TOKEN).isEmpty();
            return joined
                    ? "身份验证没通过（401）：小主机在线，但令牌不对或已被撤销，"
                            + "请在设置页重新加入家庭"
                    : "还没加入家庭（401）：小主机在线，请在设置页填名字和配对令牌加入";
        }
        if (httpCode == 403) {
            return "小主机拒绝了请求（403）：可能远程控制已暂停，或当前令牌没有这个权限";
        }
        if (httpCode > 0) {
            return "小主机返回错误（" + httpCode + "），稍后再试";
        }
        return "连不上小主机：请确认小主机已开机、手机与它连同一 WiFi，"
                + "或组网服务已启动";
    }

    /** 学到本机成员 id 就保存（来源：加入家庭回执、自己消息的回执/对账）。 */
    protected void learnMyMemberId(String memberId) {
        String id = memberId == null ? "" : memberId.trim();
        if (id.isEmpty() || id.equals(pref(KEY_MEMBER_ID))) return;
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString(KEY_MEMBER_ID, id).apply();
    }

    /** 从一条服务端消息 JSON 里取发送者成员 id（兼容几种字段名，无则空串）。 */
    protected static String memberIdOf(JSONObject m) {
        if (m == null) return "";
        for (String k : new String[]{"member_id", "sender_id", "from_id"}) {
            String v = m.optString(k).trim();
            if (!v.isEmpty()) return v;
        }
        return "";
    }

    /** 保证条目有 client_msg_id：首次生成、之后重发/重启恢复都复用同一值。 */
    protected static String ensureClientMsgId(ChatEntry e) {
        if (e.clientMsgId == null || e.clientMsgId.isEmpty()) {
            e.clientMsgId = e.localId == null || e.localId.isEmpty()
                    ? java.util.UUID.randomUUID().toString() : e.localId;
        }
        if (e.localId == null || e.localId.isEmpty()) e.localId = e.clientMsgId;
        return e.clientMsgId;
    }

    /**
     * GET 请求，带双地址回退：url 以当前小主机任一已知地址开头时，
     * 先试该地址，连接层失败（IOException，如离家后局域网地址不通）
     * 再试备用地址，成功后把生效地址切过去。HTTP 状态错误（如 401）
     * 是服务端明确答复，不回退（备用地址同机也会同样报错）。
     * 只用于 GET；POST 不自动重试，避免重复提交。
     */
    protected String httpGet(String url) throws Exception {
        java.util.List<String> tries = candidateUrls(url);
        Exception lastIo = null;
        for (int i = 0; i < tries.size(); i++) {
            String tryUrl = tries.get(i);
            HttpURLConnection c = openConn(tryUrl);
            try {
                // 有备用地址时首选地址连接超时收短，回退不用等满 8 秒
                c.setConnectTimeout(tries.size() > 1 && i == 0 ? 3500 : 8000);
                c.setReadTimeout(8000);
                authHeaders(c);
                int code = c.getResponseCode();
                java.io.InputStream in = code >= 200 && code < 300
                        ? c.getInputStream() : c.getErrorStream();
                String body = in == null ? ""
                        : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
                if (code < 200 || code >= 300) throw new HttpStatusException(code);
                promoteIfAlternate(url, tryUrl);
                return body;
            } catch (java.io.IOException e) {
                lastIo = e; // 连接层失败：试下一个候选地址
            } finally {
                c.disconnect();
            }
        }
        throw lastIo != null ? lastIo : new Exception("http failed");
    }

    /** url 的候选改写列表：原地址在前，同机备用地址在后（非小主机地址只试原样）。 */
    private java.util.List<String> candidateUrls(String url) {
        java.util.List<String> out = new java.util.ArrayList<>();
        out.add(url);
        for (String base : serverCandidates()) {
            if (url.equals(base) || url.startsWith(base + "/")) {
                String suffix = url.substring(base.length());
                for (String alt : serverCandidates()) {
                    String u = alt + suffix;
                    if (!out.contains(u)) out.add(u);
                }
                break;
            }
        }
        return out;
    }

    private void promoteIfAlternate(String origUrl, String usedUrl) {
        if (origUrl.equals(usedUrl)) return;
        for (String base : serverCandidates()) {
            if (usedUrl.equals(base) || usedUrl.startsWith(base + "/")) {
                promoteServerAddress(base);
                return;
            }
        }
    }

    /**
     * 探测连接（带双地址回退）：返回 HTTP 状态码，连接层全失败返回 -1。
     * 调用方据此区分 401/403（在线但没通过验证）与断网，不再只报通/不通。
     * 状态码答复不回退备用地址（同机备用地址答复相同），连接层失败才回退。
     */
    protected int httpProbe(String url) {
        for (String tryUrl : candidateUrls(url)) {
            try {
                HttpURLConnection c = openConn(tryUrl);
                try {
                    c.setConnectTimeout(3500);
                    c.setReadTimeout(6000);
                    authHeaders(c);
                    int code = c.getResponseCode();
                    if (code >= 200 && code < 300) {
                        promoteIfAlternate(url, tryUrl);
                    }
                    return code;
                } finally {
                    c.disconnect();
                }
            } catch (Exception ignored) {
                // 连接层失败：试下一个候选地址
            }
        }
        return -1;
    }

    // ---------- 后台新消息通知 ----------
    protected static final String MSG_CHANNEL_ID = "messages";
    protected static final int MSG_NOTIFICATION_ID = 2;

    /** 后台轮询收到家人新消息时发系统通知（前台只用未读角标，不打扰）。 */
    protected void notifyNewMessages(int count, String lastFrom, String lastText) {
        if (count <= 0) return;
        try {
            android.app.NotificationManager nm =
                    getSystemService(android.app.NotificationManager.class);
            if (nm == null) return;
            if (nm.getNotificationChannel(MSG_CHANNEL_ID) == null) {
                nm.createNotificationChannel(new android.app.NotificationChannel(
                        MSG_CHANNEL_ID, "家庭聊天消息",
                        android.app.NotificationManager.IMPORTANCE_DEFAULT));
            }
            Intent open = new Intent(this, MainActivity.class);
            android.app.PendingIntent pi = android.app.PendingIntent.getActivity(
                    this, 2, open,
                    android.app.PendingIntent.FLAG_UPDATE_CURRENT
                            | android.app.PendingIntent.FLAG_IMMUTABLE);
            String title = count > 1
                    ? "家庭聊天有 " + count + " 条新消息"
                    : (lastFrom == null || lastFrom.isEmpty()
                            ? "家庭聊天新消息" : lastFrom);
            String body = snippet(lastText == null ? "" : lastText);
            nm.notify(MSG_NOTIFICATION_ID,
                    new android.app.Notification.Builder(this, MSG_CHANNEL_ID)
                            .setContentTitle(title)
                            .setContentText(body)
                            .setStyle(new android.app.Notification.BigTextStyle()
                                    .bigText(body))
                            .setSmallIcon(android.R.drawable.stat_notify_chat)
                            .setContentIntent(pi)
                            .setAutoCancel(true)
                            .build());
        } catch (Exception ignored) {
            // 通知权限未授予等情况静默失败，未读角标仍在
        }
    }

    protected void cancelMessageNotification() {
        try {
            android.app.NotificationManager nm =
                    getSystemService(android.app.NotificationManager.class);
            if (nm != null) nm.cancel(MSG_NOTIFICATION_ID);
        } catch (Exception ignored) { }
    }

    protected String snippet(String body) {
        String one = (body == null ? "" : body).replace("\n", " ");
        return one.length() > 60 ? one.substring(0, 60) + "…" : one;
    }

    protected LinearLayout card() {
        LinearLayout c = new LinearLayout(this);
        c.setOrientation(LinearLayout.VERTICAL);
        c.setBackground(roundBg(cCard, RADIUS_CARD));
        c.setPadding(dp(20), dp(18), dp(20), dp(18));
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
