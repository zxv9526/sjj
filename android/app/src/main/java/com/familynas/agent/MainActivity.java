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
public class MainActivity extends Activity {
    private static final String PREFS = "family_nas";
    private static final String KEY_SERVER = "chat_server";
    private static final String KEY_NAME = "chat_name";
    private static final String KEY_FAMILY_TOKEN = "family_token";
    private static final String KEY_AGENT_TOKEN = "agent_token";

    private static final int GREEN = 0xFF07C160;
    private static final int DARK = 0xFF111111;
    private static final int GRAY = 0xFF666666;
    private static final int BG = 0xFFF5F5F5;

    // 设置页
    private TextView statusView;
    private Button startStopBtn;
    private EditText serverInput;
    private EditText nameInput;
    private EditText tokenInput;
    private EditText authKeyInput;
    private EditText controlInput;
    private EditText ownerTokenInput;
    private EditText setupCodeInput;
    private Button discoverBtn;
    private Button pushAdminBtn;
    private boolean discovering;
    private boolean autoDiscoverTried;
    private LinearLayout membersList;
    private long lastMsgId;
    private String agentHostname = "";

    // 聊天页
    private TextView chatConnView;
    private LinearLayout msgList;
    private ScrollView msgScroll;
    private EditText msgInput;
    private boolean chatConnected;
    private long lastDividerMs;
    private final java.util.List<TextView> pendingStatus = new java.util.ArrayList<>();
    private final java.util.List<String> pendingTexts = new java.util.ArrayList<>();
    // 语音录制：长按输入框录音，松开发送（本地气泡，服务端暂无语音接口）
    private MediaRecorder recorder;
    private MediaPlayer player;
    private File recordFile;
    private boolean recording;
    private boolean recordCancelled;
    private long recordStartMs;
    private float recordDownY;
    private static final int REQ_RECORD_AUDIO = 2;
    private static final int REQ_PICK_IMAGE = 3;
    private static final int REQ_PICK_FILE = 4;
    private static final int REQ_CALL_PERMS = 5;
    private static final long MAX_MEDIA_BYTES = 100L * 1024 * 1024;
    private AlertDialog callDialog;
    private TextView callStatusView;
    private long callStartMs;
    private boolean callMuted, callSpeaker, callCameraOff;
    // 本次通话邀请的联系人（多人视频勾选结果；为空表示普通语音/视频通话）
    private final java.util.List<String> callInvitees = new java.util.ArrayList<>();
    // 申请通话权限期间暂存的通话请求，授权后自动继续发起
    private boolean hasPendingCall;
    private boolean pendingCallVideo;
    private final java.util.List<String> pendingCallInvitees = new java.util.ArrayList<>();

    // 家庭页：只显示联系人列表（数据来自小主机 /api/members）
    private final java.util.List<String> contactNames = new java.util.ArrayList<>();
    private final java.util.List<String> contactDescs = new java.util.ArrayList<>();
    private String contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";

    private LinearLayout chatPage;
    private LinearLayout familyPage;
    private LinearLayout filesPage;
    private ScrollView settingsPage;
    private final TextView[] navItems = new TextView[4];
    // 聊天引用与搜索
    private LinearLayout quoteBar;
    private TextView quoteView;
    private String quotedName = "";
    private String quotedBody = "";
    private LinearLayout searchBar;
    private EditText searchInput;
    private final java.util.List<View> recordRows = new java.util.ArrayList<>();
    private final java.util.List<String> recordTexts = new java.util.ArrayList<>();
    // 文件页
    private TextView filesStorageView;

    private final Handler handler = new Handler(Looper.getMainLooper());
    private final ExecutorService io = Executors.newCachedThreadPool();
    private boolean polling;
    private boolean pollingMessages;
    // 启动超时检测：点启动后若一直拿不到 /uistatus，报错而不是永远“正在启动…”
    private long startRequestedAt;
    private boolean statusReceived;
    private static final long START_TIMEOUT_MS = 15000;

    private final Runnable msgPollRunnable = new Runnable() {
        @Override public void run() {
            pollMessages();
            handler.postDelayed(this, 3000);
        }
    };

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
        addSystemMsg("欢迎来到家庭聊天。连接小主机后，家人发的消息会出现在这里。");
        checkChatConnection();
        handler.postDelayed(msgPollRunnable, 1000);
    }

    // ---------- 基础控件 ----------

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

    private GradientDrawable roundBg(int color, int radiusDp) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(color);
        d.setCornerRadius(dp(radiusDp));
        return d;
    }

    private Button button(String s, int bg, int fg) {
        Button btn = new Button(this);
        btn.setText(s);
        btn.setTextSize(17);
        btn.setTextColor(fg);
        btn.setBackground(roundBg(bg, 10));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(56));
        lp.topMargin = dp(12);
        btn.setLayoutParams(lp);
        return btn;
    }

    private LinearLayout.LayoutParams matchWrap(int topDp) {
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.topMargin = dp(topDp);
        return lp;
    }

    // ---------- 整体布局：内容区 + 底部导航 ----------

    private View buildLayout() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(Color.WHITE);

        FrameLayout content = new FrameLayout(this);
        content.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        chatPage = buildChatPage();
        familyPage = buildFamilyPage();
        filesPage = buildFilesPage();
        settingsPage = buildSettingsPage();
        content.addView(chatPage);
        content.addView(familyPage);
        content.addView(filesPage);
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
        String[] labels = {"💬 聊天", "🏠 家庭", "📁 文件", "⚙ 设置"};
        for (int i = 0; i < labels.length; i++) {
            final int idx = i;
            TextView item = text(labels[i], 16, GRAY, false);
            item.setGravity(Gravity.CENTER);
            item.setPadding(0, dp(14), 0, dp(14));
            item.setLayoutParams(new LinearLayout.LayoutParams(0,
                    LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
            item.setOnClickListener(v -> showPage(idx));
            navItems[i] = item;
            nav.addView(item);
        }
        root.addView(nav);
        return root;
    }

    private void showPage(int idx) {
        chatPage.setVisibility(idx == 0 ? View.VISIBLE : View.GONE);
        familyPage.setVisibility(idx == 1 ? View.VISIBLE : View.GONE);
        filesPage.setVisibility(idx == 2 ? View.VISIBLE : View.GONE);
        settingsPage.setVisibility(idx == 3 ? View.VISIBLE : View.GONE);
        for (int i = 0; i < navItems.length; i++) {
            navItems[i].setTextColor(i == idx ? GREEN : GRAY);
            navItems[i].setTypeface(i == idx
                    ? Typeface.DEFAULT_BOLD : Typeface.DEFAULT);
        }
        if (idx == 0) checkChatConnection();
        if (idx == 1) loadMembers();
        if (idx == 2) refreshFiles();
        // 首次进入设置且还没填服务器地址时，自动在局域网找一次小主机（只找一次，不打扰）
        if (idx == 3 && !autoDiscoverTried) {
            autoDiscoverTried = true;
            if (serverBase().isEmpty()
                    && serverInput.getText().toString().trim().isEmpty()) {
                discoverHosts();
            }
        }
    }

    private TextView pageTitle(String s) {
        TextView t = text(s, 24, DARK, true);
        t.setPadding(dp(20), dp(24), dp(20), dp(8));
        return t;
    }

    // ---------- 聊天页 ----------

    private LinearLayout buildChatPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(Color.parseColor("#EDEDED"));

        LinearLayout header = new LinearLayout(this);
        header.setOrientation(LinearLayout.VERTICAL);
        header.setBackgroundColor(Color.WHITE);
        LinearLayout titleRow = new LinearLayout(this);
        titleRow.setOrientation(LinearLayout.HORIZONTAL);
        titleRow.setGravity(Gravity.CENTER_VERTICAL);
        TextView title = pageTitle("家庭聊天");
        title.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        titleRow.addView(title);
        TextView voiceCallBtn = text("📞", 20, GREEN, true);
        voiceCallBtn.setPadding(dp(10), dp(12), dp(2), dp(12));
        voiceCallBtn.setOnClickListener(v -> showCallPlaceholder(false));
        titleRow.addView(voiceCallBtn);
        TextView videoCallBtn = text("📹", 20, GREEN, true);
        videoCallBtn.setPadding(dp(8), dp(12), dp(2), dp(12));
        videoCallBtn.setOnClickListener(v -> showCallPlaceholder(true));
        titleRow.addView(videoCallBtn);
        TextView searchBtn = text("🔍 搜索", 15, GREEN, true);
        searchBtn.setPadding(dp(12), dp(12), dp(20), dp(12));
        searchBtn.setOnClickListener(v -> {
            boolean show = searchBar.getVisibility() != View.VISIBLE;
            searchBar.setVisibility(show ? View.VISIBLE : View.GONE);
            if (!show) { searchInput.setText(""); filterMessages(""); }
        });
        titleRow.addView(searchBtn);
        header.addView(titleRow);
        chatConnView = text("未连接家庭服务器", 14, GRAY, false);
        chatConnView.setPadding(dp(20), 0, dp(20), dp(12));
        header.addView(chatConnView);
        searchBar = new LinearLayout(this);
        searchBar.setOrientation(LinearLayout.HORIZONTAL);
        searchBar.setGravity(Gravity.CENTER_VERTICAL);
        searchBar.setPadding(dp(14), 0, dp(14), dp(12));
        searchBar.setVisibility(View.GONE);
        searchInput = new EditText(this);
        searchInput.setHint("搜索聊天记录（内容或名字）");
        searchInput.setTextSize(15);
        searchInput.setSingleLine(true);
        searchInput.setBackground(roundBg(BG, 8));
        searchInput.setPadding(dp(12), dp(9), dp(12), dp(9));
        searchInput.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        searchInput.addTextChangedListener(new android.text.TextWatcher() {
            public void beforeTextChanged(CharSequence c, int a, int b, int d) { }
            public void onTextChanged(CharSequence c, int a, int b, int d) {
                filterMessages(c.toString().trim());
            }
            public void afterTextChanged(android.text.Editable e) { }
        });
        searchBar.addView(searchInput);
        TextView clearBtn = text("清除", 15, GRAY, false);
        clearBtn.setPadding(dp(12), dp(10), dp(4), dp(10));
        clearBtn.setOnClickListener(v -> searchInput.setText(""));
        searchBar.addView(clearBtn);
        header.addView(searchBar);
        page.addView(header);

        msgList = new LinearLayout(this);
        msgList.setOrientation(LinearLayout.VERTICAL);
        msgList.setPadding(dp(14), dp(14), dp(14), dp(14));
        msgScroll = new ScrollView(this);
        msgScroll.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        msgScroll.addView(msgList);
        page.addView(msgScroll);

        LinearLayout inputRow = new LinearLayout(this);
        inputRow.setOrientation(LinearLayout.HORIZONTAL);
        inputRow.setGravity(Gravity.CENTER_VERTICAL);
        inputRow.setBackgroundColor(Color.WHITE);
        inputRow.setPadding(dp(12), dp(8), dp(12), dp(8));

        Button plusBtn = new Button(this);
        plusBtn.setText("＋");
        plusBtn.setTextSize(22);
        plusBtn.setTextColor(DARK);
        plusBtn.setBackground(roundBg(BG, 8));
        LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(dp(52), dp(48));
        plp.rightMargin = dp(8);
        plusBtn.setLayoutParams(plp);
        plusBtn.setOnClickListener(v -> showAttachMenu());
        inputRow.addView(plusBtn);

        msgInput = new EditText(this);
        msgInput.setHint("长按录制语音聊天，点击输入文本");
        msgInput.setTextSize(16);
        msgInput.setBackground(roundBg(BG, 8));
        msgInput.setPadding(dp(14), dp(10), dp(14), dp(10));
        msgInput.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        msgInput.setMaxLines(4);
        // 点击正常输入文本；输入框为空时长按开始录音，松开发送、上滑取消。
        // 有草稿时长按保留系统选字，避免误触丢草稿。
        // 自行计时判长按，避免与 EditText 系统选字长按冲突
        final Runnable[] longPress = new Runnable[1];
        msgInput.setOnTouchListener((v, e) -> {
            if (e.getAction() == MotionEvent.ACTION_DOWN) {
                recordDownY = e.getY();
                if (msgInput.getText().toString().trim().isEmpty()) {
                    longPress[0] = () -> startRecording();
                    handler.postDelayed(longPress[0], 450);
                }
            }
            if (!recording) {
                if ((e.getAction() == MotionEvent.ACTION_UP
                        || e.getAction() == MotionEvent.ACTION_CANCEL
                        || (e.getAction() == MotionEvent.ACTION_MOVE
                            && Math.abs(e.getY() - recordDownY) > dp(24)))
                        && longPress[0] != null) {
                    handler.removeCallbacks(longPress[0]);
                    longPress[0] = null;
                }
                return false;
            }
            if (e.getAction() == MotionEvent.ACTION_MOVE) {
                boolean cancel = recordDownY - e.getY() > dp(60);
                if (cancel != recordCancelled) {
                    recordCancelled = cancel;
                    updateRecordingHint();
                }
                return true;
            }
            if (e.getAction() == MotionEvent.ACTION_UP
                    || e.getAction() == MotionEvent.ACTION_CANCEL) {
                finishRecording(recordCancelled
                        || e.getAction() == MotionEvent.ACTION_CANCEL);
                return true;
            }
            return true;
        });
        inputRow.addView(msgInput);

        Button sendBtn = new Button(this);
        sendBtn.setText("发送");
        sendBtn.setTextSize(16);
        sendBtn.setTextColor(Color.WHITE);
        sendBtn.setBackground(roundBg(GREEN, 8));
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(
                dp(76), dp(48));
        slp.leftMargin = dp(10);
        sendBtn.setLayoutParams(slp);
        sendBtn.setOnClickListener(v -> sendMessage());
        inputRow.addView(sendBtn);
        quoteBar = new LinearLayout(this);
        quoteBar.setOrientation(LinearLayout.HORIZONTAL);
        quoteBar.setGravity(Gravity.CENTER_VERTICAL);
        quoteBar.setBackgroundColor(Color.parseColor("#F0F0F0"));
        quoteBar.setPadding(dp(14), dp(8), dp(14), dp(8));
        quoteBar.setVisibility(View.GONE);
        quoteView = text("", 13, GRAY, false);
        quoteView.setMaxLines(2);
        quoteView.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        quoteBar.addView(quoteView);
        TextView quoteCancel = text("✕", 16, GRAY, true);
        quoteCancel.setPadding(dp(12), dp(6), dp(4), dp(6));
        quoteCancel.setOnClickListener(v -> clearQuote());
        quoteBar.addView(quoteCancel);
        page.addView(quoteBar);
        page.addView(inputRow);
        return page;
    }

    private void addSystemMsg(String s) {
        TextView t = text(s, 13, Color.WHITE, false);
        t.setGravity(Gravity.CENTER);
        t.setBackground(roundBg(Color.parseColor("#C9C9C9"), 6));
        t.setPadding(dp(12), dp(6), dp(12), dp(6));
        LinearLayout row = new LinearLayout(this);
        row.setGravity(Gravity.CENTER);
        row.setPadding(dp(30), dp(8), dp(30), 0);
        row.addView(t);
        msgList.addView(row);
        scrollToBottom();
    }

    private int avatarColor(String name) {
        int[] cs = {0xFF07C160, 0xFF3B82F6, 0xFFF59E0B, 0xFFEF4444,
                0xFF8B5CF6, 0xFF06B6D4, 0xFFEC4899};
        return cs[Math.abs(name.hashCode()) % cs.length];
    }

    private TextView avatarView(String name, int sizeDp) {
        String init = name == null || name.isEmpty() ? "家" : name.substring(0, 1);
        TextView a = text(init, 16, Color.WHITE, true);
        a.setGravity(Gravity.CENTER);
        a.setBackground(roundBg(avatarColor(name == null ? "" : name), sizeDp / 2));
        a.setLayoutParams(new LinearLayout.LayoutParams(dp(sizeDp), dp(sizeDp)));
        return a;
    }

    private void maybeDivider(long ms) {
        if (ms <= 0) ms = System.currentTimeMillis();
        if (lastDividerMs == 0 || ms - lastDividerMs > 5 * 60 * 1000) {
            lastDividerMs = ms;
            String label = new SimpleDateFormat("M月d日 HH:mm", Locale.CHINA)
                    .format(new Date(ms));
            TextView t = text(label, 12, Color.WHITE, false);
            t.setGravity(Gravity.CENTER);
            t.setBackground(roundBg(Color.parseColor("#C9C9C9"), 6));
            t.setPadding(dp(10), dp(4), dp(10), dp(4));
            LinearLayout row = new LinearLayout(this);
            row.setGravity(Gravity.CENTER);
            row.setPadding(0, dp(14), 0, dp(2));
            row.addView(t);
            msgList.addView(row);
        }
    }

    /** 返回状态 TextView（仅自己消息），供发送中/已发送/失败更新。 */
    private TextView addBubble(String name, String body, boolean mine) {
        return addBubble(name, body, mine, System.currentTimeMillis());
    }

    private TextView addBubble(String name, String body, boolean mine, long ms) {
        return addBubble(name, body, mine, ms, null);
    }

    private TextView addBubble(String name, String body, boolean mine, long ms,
                               Runnable onBubbleClick) {
        maybeDivider(ms);
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setGravity(mine ? Gravity.END : Gravity.START);
        String time = new SimpleDateFormat("HH:mm", Locale.CHINA).format(new Date(ms));
        TextView meta = text(mine ? time : name + "  " + time, 12, GRAY, false);
        meta.setPadding(dp(4), 0, dp(4), dp(3));
        col.addView(meta);
        TextView bubble = text(body, 16, DARK, false);
        bubble.setBackground(roundBg(mine ? 0xFF95EC69 : Color.WHITE, 8));
        bubble.setPadding(dp(14), dp(10), dp(14), dp(10));
        bubble.setMaxWidth(dp(260));
        bubble.setOnLongClickListener(v -> {
            new AlertDialog.Builder(this)
                    .setItems(new String[]{"引用回复", "复制"}, (d, which) -> {
                        if (which == 0) {
                            quotedName = mine ? "我" : name;
                            quotedBody = body;
                            quoteView.setText("引用 " + quotedName + "：" + snippet(body));
                            quoteBar.setVisibility(View.VISIBLE);
                            msgInput.requestFocus();
                        } else {
                            ClipboardManager cm = getSystemService(ClipboardManager.class);
                            if (cm != null) cm.setPrimaryClip(
                                    ClipData.newPlainText("msg", body));
                            Toast.makeText(this, "已复制", Toast.LENGTH_SHORT).show();
                        }
                    }).show();
            return true;
        });
        if (onBubbleClick != null) bubble.setOnClickListener(v -> onBubbleClick.run());
        col.addView(bubble);
        TextView status = null;
        if (mine) {
            status = text("", 12, GRAY, false);
            status.setPadding(dp(4), dp(3), dp(4), 0);
            col.addView(status);
        }
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(mine ? Gravity.END : Gravity.START);
        row.setPadding(0, dp(10), 0, 0);
        TextView av = avatarView(mine ? mySenderName() : name, 40);
        if (mine) {
            row.addView(col);
            LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(dp(40), dp(40));
            alp.leftMargin = dp(8); av.setLayoutParams(alp);
            row.addView(av);
        } else {
            LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(dp(40), dp(40));
            alp.rightMargin = dp(8); av.setLayoutParams(alp);
            row.addView(av);
            row.addView(col);
        }
        msgList.addView(row);
        recordRows.add(row);
        recordTexts.add((mine ? "我" : name) + " " + body);
        scrollToBottom();
        return status;
    }

    private void scrollToBottom() {
        msgScroll.post(() -> msgScroll.fullScroll(View.FOCUS_DOWN));
    }

    private String serverBase() {
        SharedPreferences p = getSharedPreferences(PREFS, MODE_PRIVATE);
        String s = p.getString(KEY_SERVER, "").trim();
        while (s.endsWith("/")) s = s.substring(0, s.length() - 1);
        return s;
    }

    private void setChatConn(boolean ok, String label) {
        chatConnected = ok;
        chatConnView.setText(label);
        chatConnView.setTextColor(ok ? GREEN : Color.parseColor("#B00020"));
    }


    private String pref(String k) {
        return getSharedPreferences(PREFS, MODE_PRIVATE).getString(k, "").trim();
    }

    private String mySenderName() {
        String n = pref(KEY_NAME);
        return n.isEmpty() ? "机主" : n;
    }

    private String normalizeServerUrl(String raw) {
        String s = raw == null ? "" : raw.trim();
        while (s.endsWith("/")) s = s.substring(0, s.length() - 1);
        if (s.isEmpty()) return "";
        if (!s.startsWith("http://") && !s.startsWith("https://")) {
            s = "http://" + s;
            // 仅输入裸 IP / 主机名且未带端口时，默认补 :8766 聊天端口
            String auth = s.substring("http://".length());
            if (!auth.contains("/") && !auth.contains(":")) {
                s = s + ":8766";
            }
        }
        return s;
    }

    private void authHeaders(HttpURLConnection c) {
        String ft = pref(KEY_FAMILY_TOKEN);
        if (!ft.isEmpty()) c.setRequestProperty("X-Family-Token", ft);
        String at = pref(KEY_AGENT_TOKEN);
        if (!at.isEmpty()) c.setRequestProperty("X-Agent-Token", at);
    }

    private String httpGet(String url) throws Exception {
        HttpURLConnection c = (HttpURLConnection) new URL(url).openConnection();
        c.setConnectTimeout(3000); c.setReadTimeout(3000);
        authHeaders(c);
        int code = c.getResponseCode();
        java.io.InputStream in = code >= 200 && code < 300 ? c.getInputStream() : c.getErrorStream();
        String body = in == null ? "" : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
        c.disconnect();
        if (code < 200 || code >= 300) throw new Exception("http " + code);
        return body;
    }

    /** 轮询拉取新消息并显示（每 3 秒）。 */
    private void pollMessages() {
        String base = serverBase();
        if (base.isEmpty() || pollingMessages || io.isShutdown()) return;
        pollingMessages = true;
        final long reqSince = lastMsgId;
        final String expectedBase = base;
        io.execute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(expectedBase + "/api/messages?since=" + reqSince));
                org.json.JSONArray arr = o.optJSONArray("messages");
                handler.post(() -> {
                    pollingMessages = false;
                    if (!expectedBase.equals(serverBase())) return;
                    setChatConn(true, "已连接家庭服务器");
                    if (o.optBoolean("has_more")) handler.postDelayed(
                            MainActivity.this::pollMessages, 300);
                    if (arr == null) return;
                    String me = mySenderName();
                    for (int i = 0; i < arr.length(); i++) {
                        JSONObject m = arr.optJSONObject(i);
                        if (m == null) continue;
                        long id = m.optLong("id");
                        if (id <= lastMsgId) continue;
                        lastMsgId = id;
                        String from = m.optString("from");
                        String txt = m.optString("text");
                        boolean mine = from.equals(me);
                        int pi = mine ? pendingTexts.indexOf(txt) : -1;
                        if (pi >= 0) {
                            pendingTexts.remove(pi);
                            TextView st = pendingStatus.remove(pi);
                            if (st != null) st.setText("已发送");
                        } else {
                            String mediaId = m.optString("media_id");
                            String kind = m.optString("kind");
                            String mediaName = m.optString("media_name");
                            Runnable click = mediaId.isEmpty() ? null
                                    : () -> openRemoteMedia(mediaId, kind, mediaName);
                            addBubble(from, txt, mine, m.optLong("unix_ms"), click);
                        }
                    }
                });
            } catch (Exception e) {
                handler.post(() -> {
                    pollingMessages = false;
                    setChatConn(false, "未连接家庭服务器，请确认小主机已开机");
                });
            }
        });
    }

    /** 拉取家庭联系人并刷新家庭页列表；失败时保留已有列表，无列表则显示空状态说明。 */
    private void loadMembers() {
        String base = serverBase();
        if (membersList == null) return;
        if (base.isEmpty()) {
            contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
            renderContacts();
            return;
        }
        io.execute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/api/members"));
                org.json.JSONArray arr = o.optJSONArray("members");
                java.util.List<String> names = new java.util.ArrayList<>();
                java.util.List<String> descs = new java.util.ArrayList<>();
                if (arr != null) {
                    for (int i = 0; i < arr.length(); i++) {
                        JSONObject m = arr.optJSONObject(i);
                        if (m == null) continue;
                        String name = m.optString("name").trim();
                        if (name.isEmpty() || names.contains(name)) continue;
                        names.add(name);
                        descs.add(joinedLabel(m.optString("joined")));
                    }
                }
                handler.post(() -> {
                    contactNames.clear();
                    contactNames.addAll(names);
                    contactDescs.clear();
                    contactDescs.addAll(descs);
                    contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
                    renderContacts();
                });
            } catch (Exception e) {
                handler.post(() -> {
                    if (contactNames.isEmpty())
                        contactsEmptyDesc = "连不上小主机，确认开机后重新进入本页";
                    renderContacts();
                });
            }
        });
    }

    /** 家庭页联系人列表渲染：只显示联系人，无联系人时显示空状态（点按去设置页）。 */
    private void renderContacts() {
        if (membersList == null) return;
        membersList.removeAllViews();
        membersList.addView(text("联系人"
                + (contactNames.isEmpty() ? "" : "（" + contactNames.size() + "人）"),
                18, DARK, true));
        if (contactNames.isEmpty()) {
            View empty = memberRow("暂无联系人", contactsEmptyDesc);
            empty.setOnClickListener(v -> showPage(3));
            membersList.addView(empty);
            return;
        }
        for (int i = 0; i < contactNames.size(); i++) {
            membersList.addView(memberRow(contactNames.get(i),
                    i < contactDescs.size() ? contactDescs.get(i) : "已加入家庭"));
        }
    }

    /** 用配对令牌加入家庭，换成员令牌保存。 */
    private void joinFamily() {
        String base = serverBase();
        String name = nameInput.getText().toString().trim();
        String at = tokenInput.getText().toString().trim();
        if (base.isEmpty() || name.isEmpty() || at.isEmpty()) {
            Toast.makeText(this, "请填服务器地址、你的名字和配对令牌", Toast.LENGTH_SHORT).show();
            return;
        }
        io.execute(() -> {
            try {
                HttpURLConnection c = (HttpURLConnection) new URL(base + "/api/members").openConnection();
                c.setRequestMethod("POST"); c.setDoOutput(true);
                c.setConnectTimeout(3000); c.setReadTimeout(3000);
                c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
                c.setRequestProperty("X-Agent-Token", at);
                JSONObject o = new JSONObject(); o.put("name", name);
                try (OutputStream out = c.getOutputStream()) {
                    out.write(o.toString().getBytes(StandardCharsets.UTF_8));
                }
                int code = c.getResponseCode();
                InputStream respIn = code < 300 ? c.getInputStream() : c.getErrorStream();
                String body = respIn == null ? "" : new String(
                        readAllBytesCompat(respIn), StandardCharsets.UTF_8);
                c.disconnect();
                if (code < 200 || code >= 300) throw new Exception(body);
                String ft = new JSONObject(body).optString("family_token");
                getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                        .putString(KEY_NAME, name).putString(KEY_FAMILY_TOKEN, ft)
                        .putString(KEY_AGENT_TOKEN, at).apply();
                handler.post(() -> {
                    Toast.makeText(this, "已加入家庭", Toast.LENGTH_SHORT).show();
                    lastMsgId = 0; pollMessages(); loadMembers();
                });
            } catch (Exception e) {
                handler.post(() -> Toast.makeText(this,
                        "加入失败，请确认地址和配对令牌", Toast.LENGTH_SHORT).show());
            }
        });
    }

    /** 探测小主机聊天服务；地址未填或连不上时提示未连接。 */
    private void checkChatConnection() {
        String base = serverBase();
        if (base.isEmpty()) {
            setChatConn(false, "未连接家庭服务器（去“设置”填写服务器地址）");
            return;
        }
        io.execute(() -> {
            boolean ok = httpOk(base + "/health") || httpOk(base + "/api/messages");
            handler.post(() -> setChatConn(ok, ok
                    ? "已连接家庭服务器"
                    : "未连接家庭服务器，请确认小主机已开机"));
        });
    }

    private boolean httpOk(String url) {
        try {
            HttpURLConnection c = (HttpURLConnection) new URL(url).openConnection();
            c.setConnectTimeout(2000);
            c.setReadTimeout(2000);
            int code = c.getResponseCode();
            c.disconnect();
            return code == 200;
        } catch (Exception e) {
            return false;
        }
    }

    private void startRecording() {
        if (recording) return;
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO)
                != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.RECORD_AUDIO},
                    REQ_RECORD_AUDIO);
            Toast.makeText(this, "请允许录音权限后，再长按录音", Toast.LENGTH_LONG).show();
            return;
        }
        try {
            File dir = new File(getCacheDir(), "voice");
            if (!dir.exists()) dir.mkdirs();
            recordFile = new File(dir, "voice_" + System.currentTimeMillis() + ".m4a");
            recorder = new MediaRecorder();
            recorder.setAudioSource(MediaRecorder.AudioSource.MIC);
            recorder.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4);
            recorder.setAudioEncoder(MediaRecorder.AudioEncoder.AAC);
            recorder.setAudioSamplingRate(16000);
            recorder.setAudioEncodingBitRate(32000);
            recorder.setAudioChannels(1);
            recorder.setOutputFile(recordFile.getAbsolutePath());
            recorder.prepare();
            recorder.start();
            recording = true;
            recordCancelled = false;
            recordStartMs = System.currentTimeMillis();
            msgInput.setBackground(roundBg(Color.parseColor("#FDE8E8"), 8));
            updateRecordingHint();
            handler.postDelayed(this::tickRecording, 500);
        } catch (Exception e) {
            releaseRecorder();
            Toast.makeText(this, "录音启动失败，请检查麦克风权限", Toast.LENGTH_SHORT).show();
        }
    }

    private void tickRecording() {
        if (!recording) return;
        updateRecordingHint();
        handler.postDelayed(this::tickRecording, 500);
    }

    private void updateRecordingHint() {
        long sec = Math.max(0, (System.currentTimeMillis() - recordStartMs) / 1000);
        msgInput.setHint(recordCancelled
                ? "松开取消录音"
                : "正在录音 " + sec + "″…松开发送，上滑取消");
    }

    private void finishRecording(boolean cancel) {
        if (!recording) return;
        recording = false;
        long sec = Math.max(0, Math.round(
                (System.currentTimeMillis() - recordStartMs) / 1000f));
        boolean stopped = false;
        if (recorder != null) {
            try { recorder.stop(); stopped = true; } catch (Exception ignored) { }
        }
        releaseRecorder();
        msgInput.setBackground(roundBg(BG, 8));
        msgInput.setHint("长按录制语音聊天，点击输入文本");
        File f = recordFile;
        recordFile = null;
        if (cancel) {
            if (f != null) f.delete();
            Toast.makeText(this, "已取消录音", Toast.LENGTH_SHORT).show();
            return;
        }
        if (!stopped || sec < 1 || f == null || !f.exists() || f.length() == 0) {
            if (f != null) f.delete();
            Toast.makeText(this, "录音太短，长按久一点再松开", Toast.LENGTH_SHORT).show();
            return;
        }
        String label = "🎤 语音消息 " + sec + "″";
        TextView status = addBubble("我", label + "（点击播放）",
                true, System.currentTimeMillis(), () -> playVoice(f));
        if (serverBase().isEmpty()) {
            if (status != null) status.setText("未连接，仅本机预览");
        } else {
            uploadMedia("voice", f.getName(), f.length(), "audio/mp4", (int) sec,
                    label, status, () -> new FileInputStream(f));
        }
    }

    private void releaseRecorder() {
        if (recorder != null) {
            try { recorder.reset(); } catch (Exception ignored) { }
            try { recorder.release(); } catch (Exception ignored) { }
            recorder = null;
        }
    }

    private void playVoice(File f) {
        try {
            if (player != null) {
                player.stop();
                player.release();
                player = null;
                return;
            }
            player = new MediaPlayer();
            player.setDataSource(f.getAbsolutePath());
            player.setOnCompletionListener(mp -> {
                mp.release();
                if (player == mp) player = null;
            });
            player.prepare();
            player.start();
            Toast.makeText(this, "正在播放，再点一次停止", Toast.LENGTH_SHORT).show();
        } catch (Exception e) {
            if (player != null) { player.release(); player = null; }
            Toast.makeText(this, "语音播放失败", Toast.LENGTH_SHORT).show();
        }
    }


    // ---------- 媒体发送（图片/文件/语音）与通话占位 ----------

    private interface StreamSupplier { InputStream open() throws Exception; }

    private void showAttachMenu() {
        new AlertDialog.Builder(this).setTitle("发送")
                .setItems(new String[]{"🖼 发送图片", "📎 发送文件",
                        "📞 语音通话", "📹 视频通话"}, (d, which) -> {
                    if (which == 0) pickMedia(true);
                    else if (which == 1) pickMedia(false);
                    else showCallPlaceholder(which == 3);
                }).show();
    }

    private void pickMedia(boolean image) {
        Intent i = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        i.addCategory(Intent.CATEGORY_OPENABLE);
        i.setType(image ? "image/*" : "*/*");
        try {
            startActivityForResult(i, image ? REQ_PICK_IMAGE : REQ_PICK_FILE);
        } catch (Exception e) {
            Toast.makeText(this, "打不开文件选择器", Toast.LENGTH_SHORT).show();
        }
    }

    @Override
    protected void onActivityResult(int req, int result, Intent data) {
        super.onActivityResult(req, result, data);
        if (result != RESULT_OK || data == null || data.getData() == null) return;
        if (req != REQ_PICK_IMAGE && req != REQ_PICK_FILE) return;
        Uri uri = data.getData();
        String name = "file", mime = getContentResolver().getType(uri);
        long size = -1;
        try (Cursor c = getContentResolver().query(uri,
                new String[]{OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE},
                null, null, null)) {
            if (c != null && c.moveToFirst()) {
                name = c.getString(0);
                if (!c.isNull(1)) size = c.getLong(1);
            }
        } catch (Exception ignored) { }
        if (name == null || name.isEmpty()) name = "file";
        if (!name.contains(".")) {
            if (req == REQ_PICK_IMAGE) {
                if ("image/png".equals(mime)) name += ".png";
                else if ("image/webp".equals(mime)) name += ".webp";
                else if ("image/gif".equals(mime)) name += ".gif";
                else name += ".jpg";
            } else if (mime != null) {
                String ext = android.webkit.MimeTypeMap.getSingleton()
                        .getExtensionFromMimeType(mime);
                if (ext != null && !ext.isEmpty()) name += "." + ext;
            }
        }
        if (size > MAX_MEDIA_BYTES) {
            Toast.makeText(this, "文件太大（最多100MB）", Toast.LENGTH_LONG).show();
            return;
        }
        String kind = req == REQ_PICK_IMAGE ? "image"
                : (mime != null && mime.startsWith("video/") ? "video" : "file");
        String icon = "image".equals(kind) ? "🖼 图片 " : "video".equals(kind)
                ? "🎬 视频 " : "📎 文件 ";
        String label = icon + name;
        final String fname = name;
        Runnable click = "image".equals(kind) ? () -> previewImage(uri) : null;
        TextView status = addBubble("我", label, true,
                System.currentTimeMillis(), click);
        if (serverBase().isEmpty()) {
            if (status != null) status.setText("未连接，仅本机预览");
            return;
        }
        uploadMedia(kind, fname, size, mime == null ? "application/octet-stream" : mime,
                0, label, status, () -> getContentResolver().openInputStream(uri));
    }

    private void uploadMedia(String kind, String name, long size, String mime,
                             int durationSec, String label, TextView status,
                             StreamSupplier supplier) {
        String base = serverBase();
        if (status != null) {
            status.setText("上传中…");
            status.setTextColor(GRAY);
            status.setOnClickListener(null);
        }
        pendingTexts.add(label);
        pendingStatus.add(status);
        io.execute(() -> {
            boolean ok = false;
            try {
                String url = base + "/api/media?kind=" + kind
                        + "&duration_sec=" + durationSec + "&from="
                        + URLEncoder.encode(mySenderName(), "UTF-8");
                HttpURLConnection c = (HttpURLConnection) new URL(url).openConnection();
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(120000);
                c.setRequestProperty("Content-Type", mime);
                c.setRequestProperty("X-File-Name",
                        URLEncoder.encode(name, "UTF-8").replace("+", "%20"));
                authHeaders(c);
                if (size > 0) c.setFixedLengthStreamingMode(size);
                else c.setChunkedStreamingMode(8192);
                long sent = 0; int lastPct = -1;
                try (InputStream in = supplier.open();
                     OutputStream out = c.getOutputStream()) {
                    byte[] buf = new byte[8192]; int n;
                    while ((n = in.read(buf)) > 0) {
                        out.write(buf, 0, n);
                        sent += n;
                        if (size > 0 && status != null) {
                            int pct = (int) (sent * 100 / size);
                            if (pct != lastPct) {
                                lastPct = pct;
                                handler.post(() -> status.setText("上传中 " + pct + "%"));
                            }
                        }
                    }
                }
                int code = c.getResponseCode();
                if (code >= 200 && code < 300) ok = true;
                c.disconnect();
            } catch (Exception ignored) { }
            final boolean success = ok;
            handler.post(() -> {
                if (success) {
                    setChatConn(true, "已连接家庭服务器");
                    pollMessages(); // 轮询会把状态置为已发送并去重
                } else {
                    int pi = pendingTexts.indexOf(label);
                    if (pi >= 0) { pendingTexts.remove(pi); pendingStatus.remove(pi); }
                    if (status != null) {
                        status.setText("上传失败，点这里重发");
                        status.setTextColor(Color.parseColor("#B00020"));
                        status.setOnClickListener(v -> uploadMedia(kind, name, size,
                                mime, durationSec, label, status, supplier));
                    }
                }
            });
        });
    }

    private void previewImage(Uri uri) {
        try {
            ImageView iv = new ImageView(this);
            iv.setImageURI(uri);
            iv.setAdjustViewBounds(true);
            new AlertDialog.Builder(this).setView(iv)
                    .setPositiveButton("关闭", null).show();
        } catch (Exception e) {
            Toast.makeText(this, "图片打不开", Toast.LENGTH_SHORT).show();
        }
    }

    /** 点击家人发的媒体：下载到缓存后播放/预览。 */
    private void openRemoteMedia(String mediaId, String kind, String mediaName) {
        String base = serverBase();
        if (base.isEmpty()) return;
        Toast.makeText(this, "正在下载…", Toast.LENGTH_SHORT).show();
        io.execute(() -> {
            try {
                HttpURLConnection c = (HttpURLConnection) new URL(
                        base + "/api/media/" + mediaId).openConnection();
                c.setConnectTimeout(5000); c.setReadTimeout(120000);
                authHeaders(c);
                if (c.getResponseCode() != 200) throw new Exception("http");
                File dir = new File(getCacheDir(), "media");
                if (!dir.exists()) dir.mkdirs();
                String safe = mediaName == null || mediaName.isEmpty()
                        ? mediaId : mediaName.replaceAll("[\\\\/:*?\"<>|]", "_");
                String prefix = mediaId.length() >= 8 ? mediaId.substring(0, 8) : mediaId;
                File f = new File(dir, prefix + "_" + safe);
                try (InputStream in = c.getInputStream();
                     OutputStream out = new FileOutputStream(f)) {
                    byte[] buf = new byte[8192]; int n;
                    while ((n = in.read(buf)) > 0) out.write(buf, 0, n);
                }
                c.disconnect();
                handler.post(() -> {
                    if ("voice".equals(kind)) playVoice(f);
                    else if ("image".equals(kind)) {
                        BitmapFactory.Options opts = new BitmapFactory.Options();
                        opts.inJustDecodeBounds = true;
                        BitmapFactory.decodeFile(f.getAbsolutePath(), opts);
                        int sample = 1;
                        while (opts.outWidth / sample > 2048 || opts.outHeight / sample > 2048) {
                            sample *= 2;
                        }
                        opts.inJustDecodeBounds = false;
                        opts.inSampleSize = sample;
                        android.graphics.Bitmap bmp = BitmapFactory.decodeFile(
                                f.getAbsolutePath(), opts);
                        if (bmp == null) {
                            Toast.makeText(this, "图片无法打开（格式不支持或已损坏）",
                                    Toast.LENGTH_SHORT).show();
                            return;
                        }
                        ImageView iv = new ImageView(this);
                        iv.setImageBitmap(bmp);
                        iv.setAdjustViewBounds(true);
                        new AlertDialog.Builder(this).setView(iv)
                                .setPositiveButton("关闭", null).show();
                    } else {
                        Toast.makeText(this, "已下载到本机缓存：" + safe,
                                Toast.LENGTH_LONG).show();
                    }
                });
            } catch (Exception e) {
                handler.post(() -> Toast.makeText(this,
                        "下载失败，请确认小主机在线", Toast.LENGTH_SHORT).show());
            }
        });
    }

    /** 语音/视频通话界面占位：WebRTC 信令与媒体通道后续接入。 */
    private void showCallPlaceholder(boolean video) {
        showCallPlaceholder(video, null);
    }

    /**
     * 通话界面占位。invitees 非空表示多人视频聊天（家庭页勾选联系人邀请），
     * 界面显示被邀请人头像与名单；真实邀请信令随 WebRTC 后续接入。
     */
    private void showCallPlaceholder(boolean video, java.util.List<String> invitees) {
        java.util.List<String> invited = invitees == null
                ? new java.util.ArrayList<>() : new java.util.ArrayList<>(invitees);
        java.util.List<String> perms = new java.util.ArrayList<>();
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO)
                != PackageManager.PERMISSION_GRANTED)
            perms.add(Manifest.permission.RECORD_AUDIO);
        if (video && checkSelfPermission(Manifest.permission.CAMERA)
                != PackageManager.PERMISSION_GRANTED)
            perms.add(Manifest.permission.CAMERA);
        if (!perms.isEmpty()) {
            // 暂存本次通话（含已勾选联系人），授权后自动继续，不用重新勾选
            hasPendingCall = true;
            pendingCallVideo = video;
            pendingCallInvitees.clear();
            pendingCallInvitees.addAll(invited);
            requestPermissions(perms.toArray(new String[0]), REQ_CALL_PERMS);
            Toast.makeText(this, "请允许权限，允许后将继续发起通话",
                    Toast.LENGTH_LONG).show();
            return;
        }
        callInvitees.clear();
        callInvitees.addAll(invited);
        boolean group = !callInvitees.isEmpty();
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setGravity(Gravity.CENTER_HORIZONTAL);
        col.setPadding(dp(24), dp(28), dp(24), dp(16));
        col.setBackgroundColor(Color.parseColor("#1F2937"));
        if (group) {
            // 被邀请联系人头像排成一行（最多显示 5 个，其余用 +N 表示）
            LinearLayout avRow = new LinearLayout(this);
            avRow.setOrientation(LinearLayout.HORIZONTAL);
            avRow.setGravity(Gravity.CENTER);
            int shown = Math.min(callInvitees.size(), 5);
            for (int k = 0; k < shown; k++) {
                TextView av = avatarView(callInvitees.get(k), 56);
                av.setTextSize(22);
                LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(dp(56), dp(56));
                alp.leftMargin = dp(4); alp.rightMargin = dp(4);
                av.setLayoutParams(alp);
                avRow.addView(av);
            }
            if (callInvitees.size() > shown) {
                TextView more = text("+" + (callInvitees.size() - shown),
                        16, Color.WHITE, true);
                more.setGravity(Gravity.CENTER);
                more.setBackground(roundBg(Color.parseColor("#374151"), 28));
                LinearLayout.LayoutParams mlp = new LinearLayout.LayoutParams(dp(56), dp(56));
                mlp.leftMargin = dp(4); mlp.rightMargin = dp(4);
                more.setLayoutParams(mlp);
                avRow.addView(more);
            }
            col.addView(avRow);
        } else {
            TextView av = avatarView("家", 88);
            av.setTextSize(36);
            col.addView(av);
        }
        TextView title = text(group ? "多人视频聊天"
                : (video ? "视频通话" : "语音通话"), 22, Color.WHITE, true);
        title.setPadding(0, dp(16), 0, 0);
        col.addView(title);
        if (group) {
            TextView names = text("邀请：" + String.join("、", callInvitees),
                    15, Color.parseColor("#D1D5DB"), false);
            names.setGravity(Gravity.CENTER);
            names.setPadding(0, dp(8), 0, 0);
            col.addView(names);
        }
        if (video) {
            TextView preview = text("📹 摄像头预览\n（WebRTC 接入后显示）", 15,
                    Color.parseColor("#D1D5DB"), false);
            preview.setGravity(Gravity.CENTER);
            preview.setBackground(roundBg(Color.parseColor("#374151"), 12));
            preview.setPadding(dp(40), dp(36), dp(40), dp(36));
            LinearLayout.LayoutParams vlp = matchWrap(16);
            preview.setLayoutParams(vlp);
            col.addView(preview);
        }
        callStatusView = text(group
                ? "正在邀请 " + callInvitees.size() + " 位家人加入…"
                : "正在呼叫家人…", 15, Color.parseColor("#D1D5DB"), false);
        callStatusView.setPadding(0, dp(10), 0, 0);
        col.addView(callStatusView);
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER);
        row.setPadding(0, dp(22), 0, 0);
        callMuted = callSpeaker = callCameraOff = false;
        Button muteBtn = callBtn("🎤 静音");
        muteBtn.setOnClickListener(v -> {
            callMuted = !callMuted;
            muteBtn.setText(callMuted ? "🔇 已静音" : "🎤 静音");
        });
        row.addView(muteBtn);
        Button spkBtn = callBtn("🔊 扬声器");
        spkBtn.setOnClickListener(v -> {
            callSpeaker = !callSpeaker;
            spkBtn.setText(callSpeaker ? "🔊 扬声器开" : "🔊 扬声器");
        });
        row.addView(spkBtn);
        if (video) {
            Button camBtn = callBtn("📹 摄像头");
            camBtn.setOnClickListener(v -> {
                callCameraOff = !callCameraOff;
                camBtn.setText(callCameraOff ? "🚫 已关闭" : "📹 摄像头");
            });
            row.addView(camBtn);
        }
        col.addView(row);
        Button hangBtn = button("挂断", Color.parseColor("#DC2626"), Color.WHITE);
        hangBtn.setOnClickListener(v -> endCallPlaceholder());
        col.addView(hangBtn);
        callDialog = new AlertDialog.Builder(this).setView(col)
                .setCancelable(false).create();
        callDialog.show();
        callStartMs = System.currentTimeMillis();
        handler.postDelayed(this::tickCallPlaceholder, 1000);
    }

    @Override
    public void onRequestPermissionsResult(int requestCode, String[] permissions,
                                           int[] grantResults) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults);
        if (requestCode != REQ_CALL_PERMS || !hasPendingCall) return;
        boolean granted = grantResults.length > 0;
        for (int r : grantResults) granted &= r == PackageManager.PERMISSION_GRANTED;
        boolean video = pendingCallVideo;
        java.util.List<String> invited = new java.util.ArrayList<>(pendingCallInvitees);
        hasPendingCall = false;
        pendingCallInvitees.clear();
        if (granted) {
            showCallPlaceholder(video, invited);
        } else {
            Toast.makeText(this, "未允许通话权限，无法发起通话",
                    Toast.LENGTH_LONG).show();
        }
    }

    private Button callBtn(String label) {
        Button b = new Button(this);
        b.setText(label);
        b.setTextSize(14);
        b.setTextColor(Color.WHITE);
        b.setBackground(roundBg(Color.parseColor("#374151"), 24));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, dp(48));
        lp.leftMargin = dp(6); lp.rightMargin = dp(6);
        b.setLayoutParams(lp);
        return b;
    }

    private void tickCallPlaceholder() {
        if (callDialog == null || !callDialog.isShowing()) return;
        long sec = (System.currentTimeMillis() - callStartMs) / 1000;
        boolean group = !callInvitees.isEmpty();
        if (callStatusView != null) callStatusView.setText(sec < 2
                ? (group ? "正在邀请 " + callInvitees.size() + " 位家人加入…"
                        : "正在呼叫家人…")
                : (group ? "多人视频聊天占位 " : "通话界面占位 ")
                        + String.format(Locale.CHINA, "%02d:%02d",
                                sec / 60, sec % 60) + "（WebRTC 后续接入）");
        handler.postDelayed(this::tickCallPlaceholder, 1000);
    }

    private void endCallPlaceholder() {
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        addSystemMsg(callInvitees.isEmpty()
                ? "通话已结束（界面占位，WebRTC 后续接入）"
                : "多人视频聊天已结束（已邀请：" + String.join("、", callInvitees)
                        + "；界面占位，WebRTC 后续接入）");
        callInvitees.clear();
    }

    private void sendMessage() {
        String body = msgInput.getText().toString().trim();
        if (body.isEmpty()) return;
        if (body.length() > 2000) {
            Toast.makeText(this, "消息太长（最多2000字）", Toast.LENGTH_SHORT).show();
            return;
        }
        msgInput.setText("");
        String full = quotedBody.isEmpty() ? body
                : "「引用 " + quotedName + "：" + snippet(quotedBody) + "」\n" + body;
        clearQuote();
        TextView status = addBubble("我", full, true);
        doSend(full, status);
    }

    private void doSend(String body, TextView status) {
        String base = serverBase();
        if (base.isEmpty()) {
            if (status != null) status.setText("未连接，仅本机预览");
            return;
        }
        if (status != null) {
            status.setText("发送中…");
            status.setTextColor(GRAY);
            status.setOnClickListener(null);
        }
        pendingTexts.add(body);
        pendingStatus.add(status);
        io.execute(() -> {
            boolean ok = postMessage(base, body);
            handler.post(() -> {
                if (ok) {
                    setChatConn(true, "已连接家庭服务器");
                    pollMessages();
                } else {
                    int pi = pendingTexts.indexOf(body);
                    if (pi >= 0) { pendingTexts.remove(pi); pendingStatus.remove(pi); }
                    setChatConn(false, "未连接家庭服务器，请确认小主机已开机");
                    if (status != null) {
                        status.setText("发送失败，点这里重发");
                        status.setTextColor(Color.parseColor("#B00020"));
                        status.setOnClickListener(v -> doSend(body, status));
                    }
                }
            });
        });
    }

    /** 发送到小主机聊天服务（HTTP 占位协议，服务端就绪后对齐字段）。 */
    private boolean postMessage(String base, String body) {
        try {
            HttpURLConnection c = (HttpURLConnection) new URL(
                    base + "/api/messages").openConnection();
            c.setRequestMethod("POST");
            c.setConnectTimeout(3000);
            c.setReadTimeout(3000);
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
            authHeaders(c);
            JSONObject o = new JSONObject();
            o.put("from", mySenderName());
            o.put("text", body);
            try (OutputStream out = c.getOutputStream()) {
                out.write(o.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            c.disconnect();
            return code >= 200 && code < 300;
        } catch (Exception e) {
            return false;
        }
    }

    private String snippet(String body) {
        String one = body.replace("\n", " ");
        return one.length() > 60 ? one.substring(0, 60) + "…" : one;
    }

    private void clearQuote() {
        quotedName = "";
        quotedBody = "";
        if (quoteBar != null) quoteBar.setVisibility(View.GONE);
    }

    /** 搜索过滤：只显示名字或内容含关键词的消息，空关键词恢复全部。 */
    private void filterMessages(String keyword) {
        int hits = 0;
        for (int i = 0; i < recordRows.size(); i++) {
            boolean hit = keyword.isEmpty()
                    || recordTexts.get(i).toLowerCase(Locale.ROOT)
                            .contains(keyword.toLowerCase(Locale.ROOT));
            recordRows.get(i).setVisibility(hit ? View.VISIBLE : View.GONE);
            if (hit && !keyword.isEmpty()) hits++;
        }
        chatConnView.setText(keyword.isEmpty()
                ? (chatConnected ? "已连接家庭服务器" : "未连接家庭服务器")
                : "搜索“" + keyword + "”：找到 " + hits + " 条");
    }

    // ---------- 文件页（占位，待小主机文件接口） ----------

    private LinearLayout buildFilesPage() {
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

    private View fileRow(String icon, String name, String desc) {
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

    private void refreshFiles() {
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
    private LinearLayout buildFamilyPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(BG);
        page.addView(pageTitle("家庭"));

        LinearLayout top = new LinearLayout(this);
        top.setOrientation(LinearLayout.VERTICAL);
        top.setPadding(dp(20), 0, dp(20), 0);
        Button multiVideoBtn = button("📹 多人视频聊天", GREEN, Color.WHITE);
        ((LinearLayout.LayoutParams) multiVideoBtn.getLayoutParams()).topMargin = dp(4);
        multiVideoBtn.setOnClickListener(v -> showMultiVideoInvite());
        top.addView(multiVideoBtn);
        page.addView(top);

        // 联系人可能较多，列表区可滚动
        ScrollView scroll = new ScrollView(this);
        scroll.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        scroll.setPadding(0, 0, 0, dp(20));
        scroll.setClipToPadding(false);
        membersList = card();
        scroll.addView(membersList);
        page.addView(scroll);
        renderContacts();
        return page;
    }

    /** 多人视频聊天：勾选联系人（不含自己），确认后邀请所选联系人进入通话界面。 */
    private void showMultiVideoInvite() {
        String me = pref(KEY_NAME);
        java.util.List<String> invitees = new java.util.ArrayList<>();
        for (String name : contactNames) {
            if (!name.equals(me)) invitees.add(name);
        }
        if (invitees.isEmpty()) {
            if (contactNames.isEmpty()) {
                // 列表还没拉到或未加入家庭：刷新一次并提示
                loadMembers();
                Toast.makeText(this, serverBase().isEmpty()
                        ? "暂无联系人，先在设置页加入家庭"
                        : "暂无联系人，正在刷新，请稍后再试",
                        Toast.LENGTH_LONG).show();
            } else {
                Toast.makeText(this, "还没有其他联系人，家人加入家庭后会出现在这里",
                        Toast.LENGTH_LONG).show();
            }
            return;
        }
        String[] names = invitees.toArray(new String[0]);
        boolean[] checked = new boolean[names.length];
        AlertDialog[] holder = new AlertDialog[1];
        AlertDialog dialog = new AlertDialog.Builder(this)
                .setTitle("多人视频聊天（勾选要邀请的联系人）")
                .setMultiChoiceItems(names, checked, (d, which, isChecked) -> {
                    checked[which] = isChecked;
                    if (holder[0] != null) updateInviteButtons(holder[0], checked);
                })
                .setPositiveButton("请选择联系人", (d, which) -> {
                    java.util.List<String> selected = new java.util.ArrayList<>();
                    for (int i = 0; i < names.length; i++) {
                        if (checked[i]) selected.add(names[i]);
                    }
                    if (!selected.isEmpty()) showCallPlaceholder(true, selected);
                })
                .setNeutralButton("全选", null)
                .setNegativeButton("取消", null)
                .create();
        holder[0] = dialog;
        dialog.show();
        // 全选/取消全选不关闭弹窗
        dialog.getButton(DialogInterface.BUTTON_NEUTRAL).setOnClickListener(v -> {
            boolean all = true;
            for (boolean c : checked) all &= c;
            for (int i = 0; i < checked.length; i++) {
                checked[i] = !all;
                dialog.getListView().setItemChecked(i, checked[i]);
            }
            updateInviteButtons(dialog, checked);
        });
        updateInviteButtons(dialog, checked);
    }

    /** 勾选变化时更新邀请按钮文案/可用状态与全选按钮文案。 */
    private void updateInviteButtons(AlertDialog dialog, boolean[] checked) {
        int count = 0;
        for (boolean c : checked) if (c) count++;
        Button inviteBtn = dialog.getButton(DialogInterface.BUTTON_POSITIVE);
        inviteBtn.setEnabled(count > 0);
        inviteBtn.setText(count == 0 ? "请选择联系人" : "邀请 " + count + " 人");
        dialog.getButton(DialogInterface.BUTTON_NEUTRAL)
                .setText(count == checked.length ? "取消全选" : "全选");
    }

    private LinearLayout card() {
        LinearLayout c = new LinearLayout(this);
        c.setOrientation(LinearLayout.VERTICAL);
        c.setBackground(roundBg(Color.WHITE, 12));
        c.setPadding(dp(18), dp(16), dp(18), dp(16));
        LinearLayout.LayoutParams lp = matchWrap(12);
        lp.leftMargin = dp(20);
        lp.rightMargin = dp(20);
        c.setLayoutParams(lp);
        return c;
    }

    private View memberRow(String name, String desc) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        row.setPadding(0, dp(14), 0, 0);
        TextView avatar = text(name.isEmpty() ? "家" : name.substring(0, 1), 18, Color.WHITE, true);
        avatar.setGravity(Gravity.CENTER);
        avatar.setBackground(roundBg(avatarColor(name), 22));
        avatar.setLayoutParams(new LinearLayout.LayoutParams(dp(44), dp(44)));
        row.addView(avatar);
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setPadding(dp(14), 0, 0, 0);
        col.addView(text(name + (name.equals(pref(KEY_NAME)) ? "（我）" : ""), 17, DARK, true));
        col.addView(text(desc, 14, GRAY, false));
        row.addView(col);
        return row;
    }

    private String joinedLabel(String joined) {
        if (joined == null || joined.length() < 10) return "已加入家庭";
        return joined.substring(0, 10) + " 加入";
    }

    // ---------- 设置页（原 agent 功能） ----------

    private TextView sectionTitle(String s) {
        TextView t = text(s, 15, GRAY, true);
        t.setPadding(dp(4), dp(26), 0, dp(4));
        return t;
    }

    private ScrollView buildSettingsPage() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(dp(24), dp(8), dp(24), dp(32));
        root.setBackgroundColor(BG);
        root.addView(pageTitle("设置"));
        root.addView(sectionTitle("家庭服务器"));
        TextView serverLabel = text("服务器地址（小主机聊天服务）：", 16,
                Color.parseColor("#333333"), false);
        serverLabel.setPadding(0, dp(28), 0, dp(8));
        root.addView(serverLabel);

        serverInput = new EditText(this);
        serverInput.setHint("如 http://192.168.1.10:8766");
        serverInput.setTextSize(16);
        serverInput.setSingleLine(true);
        serverInput.setBackground(roundBg(Color.WHITE, 8));
        serverInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        serverInput.setText(serverBase());
        root.addView(serverInput);

        discoverBtn = button("🔍 自动查找小主机", Color.WHITE, GREEN);
        discoverBtn.setOnClickListener(v -> discoverHosts());
        root.addView(discoverBtn);

        Button saveBtn = button("保存服务器地址", GREEN, Color.WHITE);
        saveBtn.setOnClickListener(v -> saveServer());
        root.addView(saveBtn);

        root.addView(sectionTitle("加入家庭聊天"));
        TextView joinLabel = text("你的名字 + 小主机配对令牌：", 16,
                Color.parseColor("#333333"), false);
        joinLabel.setPadding(0, dp(28), 0, dp(8));
        root.addView(joinLabel);
        nameInput = new EditText(this);
        nameInput.setHint("你的名字，如：爸爸");
        nameInput.setTextSize(16); nameInput.setSingleLine(true);
        nameInput.setBackground(roundBg(Color.WHITE, 8));
        nameInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        nameInput.setText(pref(KEY_NAME));
        root.addView(nameInput);
        tokenInput = new EditText(this);
        tokenInput.setHint("配对令牌（机主提供）");
        tokenInput.setTextSize(16); tokenInput.setSingleLine(true);
        tokenInput.setBackground(roundBg(Color.WHITE, 8));
        tokenInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        tokenInput.setText(pref(KEY_AGENT_TOKEN));
        root.addView(tokenInput);
        Button joinBtn = button("加入家庭", GREEN, Color.WHITE);
        joinBtn.setOnClickListener(v -> { saveServer(); joinFamily(); });
        root.addView(joinBtn);
        TextView addrTip = text("点“自动查找小主机”可自动填入地址（手机要和小主机连同一 WiFi）；"
                + "也可手动填小主机局域网地址，如 http://小主机局域网IP:8766，"
                + "本机 agent 运行时填 http://127.0.0.1:8766。聊天服务由小主机 agent 自带，不用另装。",
                14, GRAY, false);
        addrTip.setPadding(0, dp(12), 0, 0);
        root.addView(addrTip);


        root.addView(sectionTitle("管理员选项（组网自配）"));
        TextView adminTip = text("组网由你自己注册配置，我们不提供 Tailscale 账号："
                + "到 tailscale.com 注册，在后台 Settings → Keys 生成机密（auth key），填到下面。"
                + "可保存到本机（手机自己组网），也可下发到上方家庭服务器地址的小主机（小主机组网）。"
                + "机密不会明文显示。控制面留空用官方，自建 Headscale 才填。",
                14, GRAY, false);
        adminTip.setPadding(0, dp(8), 0, dp(8));
        root.addView(adminTip);
        authKeyInput = new EditText(this);
        authKeyInput.setHint("Tailscale 机密 tskey-auth-...");
        authKeyInput.setInputType(0x00000081); // textPassword
        authKeyInput.setTextSize(16); authKeyInput.setSingleLine(true);
        authKeyInput.setBackground(roundBg(Color.WHITE, 8));
        authKeyInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        root.addView(authKeyInput);
        controlInput = new EditText(this);
        controlInput.setHint("控制面地址（可留空）https://...");
        controlInput.setTextSize(16); controlInput.setSingleLine(true);
        controlInput.setBackground(roundBg(Color.WHITE, 8));
        controlInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        controlInput.setText(pref("ts_control_url"));
        root.addView(controlInput);
        ownerTokenInput = new EditText(this);
        ownerTokenInput.setHint("机主令牌（已配置过改配置时用）");
        ownerTokenInput.setInputType(0x00000081); // textPassword
        ownerTokenInput.setTextSize(16); ownerTokenInput.setSingleLine(true);
        ownerTokenInput.setBackground(roundBg(Color.WHITE, 8));
        ownerTokenInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        LinearLayout.LayoutParams ownerLp = matchWrap(12);
        ownerTokenInput.setLayoutParams(ownerLp);
        root.addView(ownerTokenInput);
        setupCodeInput = new EditText(this);
        setupCodeInput.setHint("首次配置码（小主机界面上的8位数字，首次下发必填）");
        setupCodeInput.setInputType(2); // number
        setupCodeInput.setTextSize(16); setupCodeInput.setSingleLine(true);
        setupCodeInput.setBackground(roundBg(Color.WHITE, 8));
        setupCodeInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        setupCodeInput.setLayoutParams(matchWrap(12));
        root.addView(setupCodeInput);
        TextView ownerTip = text("机主令牌只在小主机已配置过、要改配置时才需要；"
                + "小主机首次配置需填小主机界面上的8位首次配置码（开机 2 小时内、同一局域网）。",
                14, GRAY, false);
        ownerTip.setPadding(0, dp(8), 0, 0);
        root.addView(ownerTip);
        Button adminSaveBtn = button("保存组网配置到本机", Color.WHITE, GREEN);
        adminSaveBtn.setOnClickListener(v -> saveAdminConfig());
        root.addView(adminSaveBtn);
        pushAdminBtn = button("下发组网配置到小主机", GREEN, Color.WHITE);
        pushAdminBtn.setOnClickListener(v -> pushAdminConfigToHost());
        root.addView(pushAdminBtn);
        statusView = text("本机组网服务未启动", 16, Color.parseColor("#555555"), true);
        statusView.setGravity(Gravity.CENTER);
        statusView.setPadding(dp(16), dp(14), dp(16), dp(14));
        statusView.setBackground(roundBg(Color.WHITE, 10));
        statusView.setLayoutParams(matchWrap(12));
        root.addView(statusView);
        startStopBtn = button("启动本机组网服务", GREEN, Color.WHITE);
        startStopBtn.setOnClickListener(v -> toggleAgent());
        root.addView(startStopBtn);


        root.addView(sectionTitle("使用说明"));
        TextView tip = text(
                "\n使用说明：\n"
                        + "1. 管理员在管理员选项填自己 Tailscale 机密，下发到小主机（或保存到本机再启动组网服务）\n"
                        + "2. 自动查找或填好家庭服务器地址后，到“聊天”页和家人聊天\n"
                        + "3. 请保持本应用运行，不要划掉后台",
                15, GRAY, false);
        root.addView(tip);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(root);
        return scroll;
    }


    /** 管理员保存组网配置：存本机并下发给本地 agent（127.0.0.1:18080）。 */
    private void saveAdminConfig() {
        String key = authKeyInput.getText().toString().trim();
        String control = controlInput.getText().toString().trim();
        if (!control.isEmpty() && !control.startsWith("https://")) {
            Toast.makeText(this, "控制面地址应为 https:// 开头或留空", Toast.LENGTH_LONG).show();
            return;
        }
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString("ts_control_url", control).apply();
        io.execute(() -> {
            String msg;
            try {
                JSONObject body = new JSONObject()
                        .put("auth_key", key).put("control_url", control);
                JSONObject r = postLocal("/admin/config", body);
                msg = r.optBoolean("ok")
                        ? (r.optBoolean("restart_required")
                            ? "已保存，停止再启动后生效" : "已保存，正在连接…")
                        : "保存失败：" + r.optString("error", "");
                if (r.optBoolean("ok")) handler.post(() -> authKeyInput.setText(""));
            } catch (Exception e) {
                msg = "本机组网服务未启动：先启动，再保存组网配置";
            }
            String m = msg;
            handler.post(() -> Toast.makeText(this, m, Toast.LENGTH_LONG).show());
        });
    }


    private JSONObject postLocal(String path, JSONObject body) throws Exception {
        HttpURLConnection c = (HttpURLConnection) new URL(
                "http://127.0.0.1:18080" + path).openConnection();
        try {
            c.setRequestMethod("POST");
            c.setConnectTimeout(3000); c.setReadTimeout(3000);
            c.setRequestProperty("Content-Type", "application/json");
            c.setDoOutput(true);
            try (OutputStream out = c.getOutputStream()) {
                out.write(body.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            InputStream in = code < 400 ? c.getInputStream() : c.getErrorStream();
            String resp = in == null ? "" : new String(
                    readAllBytesCompat(in), StandardCharsets.UTF_8);
            return new JSONObject(resp);
        } finally {
            c.disconnect();
        }
    }

    private void saveServer() {
        String s = normalizeServerUrl(serverInput.getText().toString());
        if (!s.isEmpty()) serverInput.setText(s);
        String prev = serverBase();
        if (!s.equals(prev)) lastMsgId = 0;
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString(KEY_SERVER, s).apply();
        Toast.makeText(this, "已保存", Toast.LENGTH_SHORT).show();
        checkChatConnection();
    }

    // ---------- 局域网发现小主机 ----------

    /** minSdk 26 兼容读取（InputStream.readAllBytes 需 API 33），限 4MB 防爆内存。 */
    private static byte[] readAllBytesCompat(java.io.InputStream in) throws java.io.IOException {
        java.io.ByteArrayOutputStream out = new java.io.ByteArrayOutputStream();
        byte[] buf = new byte[8192]; int n;
        while ((n = in.read(buf)) != -1) {
            out.write(buf, 0, n);
            if (out.size() > 4 * 1024 * 1024) throw new java.io.IOException("response too large");
        }
        return out.toByteArray();
    }

    /**
     * 自动查找小主机：先 UDP 广播（8767）收集约 2 秒，无结果再扫描本机 /24 网段的
     * :8766/api/discover。找到后弹确认框，用户核对确认才保存，0 台提示检查 WiFi。
     */
    private void discoverHosts() {
        if (discovering) return;
        discovering = true;
        if (discoverBtn != null) {
            discoverBtn.setEnabled(false);
            discoverBtn.setText("正在查找小主机…");
        }
        io.execute(() -> {
            java.util.Map<String, JSONObject> found = udpDiscoverHosts();
            if (found.isEmpty()) {
                handler.post(() -> {
                    if (discoverBtn != null)
                        discoverBtn.setText("广播无响应，正在扫描局域网…");
                });
                found = subnetScanHosts();
            }
            java.util.Map<String, JSONObject> result = found;
            handler.post(() -> finishDiscover(result));
        });
    }

    private void finishDiscover(java.util.Map<String, JSONObject> found) {
        discovering = false;
        if (discoverBtn != null) {
            discoverBtn.setEnabled(true);
            discoverBtn.setText("🔍 自动查找小主机");
        }
        if (found.isEmpty()) {
            Toast.makeText(this, "没找到小主机：请确认手机与小主机连同一 WiFi，"
                    + "且小主机已开机，再点“自动查找小主机”重试",
                    Toast.LENGTH_LONG).show();
            return;
        }
        java.util.List<String> ips = new java.util.ArrayList<>(found.keySet());
        if (ips.size() == 1) {
            JSONObject o = found.get(ips.get(0));
            String host = o.optString("hostname").trim();
            new AlertDialog.Builder(this).setTitle("确认使用这台小主机？")
                .setMessage((host.isEmpty() ? "小主机" : host) + "（" + ips.get(0) + ":" + discoverPort(o) + "）· "
                    + ((o.optBoolean("configured") && !o.optBoolean("need_activation")) ? "已配置" : "未配置")
                    + "\n请核对名称/IP 是你自己的小主机，确认后才保存地址。")
                .setNegativeButton("不是这台", null)
                .setPositiveButton("确认使用", (d,w) -> applyDiscovered(ips.get(0), o)).show();
            return;
        }
        String[] labels = new String[ips.size()];
        for (int i = 0; i < ips.size(); i++) {
            JSONObject o = found.get(ips.get(i));
            String host = o.optString("hostname").trim();
            boolean configured = o.optBoolean("configured")
                    && !o.optBoolean("need_activation");
            labels[i] = (host.isEmpty() ? "小主机" : host)
                    + "（" + ips.get(i) + ":" + discoverPort(o) + "）· "
                    + (configured ? "已配置" : "未配置");
        }
        new AlertDialog.Builder(this)
                .setTitle("找到多台小主机，选一台")
                .setItems(labels, (d, which) ->
                        applyDiscovered(ips.get(which), found.get(ips.get(which))))
                .setNegativeButton("取消", null)
                .show();
    }

    private int discoverPort(JSONObject o) {
        int port = o.optInt("chat_port", 8766);
        return port > 0 && port <= 65535 ? port : 8766;
    }

    /** 把找到的小主机地址填入 serverInput 并保存，随后探测聊天连接。 */
    private void applyDiscovered(String ip, JSONObject o) {
        String addr = "http://" + ip + ":" + discoverPort(o);
        if (!addr.equals(serverBase())) lastMsgId = 0;
        serverInput.setText(addr);
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString(KEY_SERVER, addr).apply();
        String host = o.optString("hostname").trim();
        String msg = "已找到小主机" + (host.isEmpty() ? "" : "（" + host + "）")
                + "，已填入并保存：" + addr;
        if (!o.optBoolean("configured") || o.optBoolean("need_activation")) {
            msg += "。它尚未配置组网，管理员可在下方填机密后点“下发组网配置到小主机”";
        }
        Toast.makeText(this, msg, Toast.LENGTH_LONG).show();
        checkChatConnection();
    }

    /** UDP 广播发现：发 "FAMILY_NAS_DISCOVER v1" 到 8767，收集约 2 秒的 JSON 回复。 */
    private java.util.Map<String, JSONObject> udpDiscoverHosts() {
        java.util.Map<String, JSONObject> found = new java.util.LinkedHashMap<>();
        WifiManager.MulticastLock lock = null;
        DatagramSocket socket = null;
        try {
            try {
                WifiManager wm = (WifiManager) getApplicationContext()
                        .getSystemService(WIFI_SERVICE);
                if (wm != null) {
                    lock = wm.createMulticastLock("family-nas-discover");
                    lock.setReferenceCounted(false);
                    lock.acquire();
                }
            } catch (Exception ignored) {
                // 拿不到组播锁也照常广播，多数机型广播包不受影响
            }
            socket = new DatagramSocket();
            socket.setBroadcast(true);
            byte[] payload = "FAMILY_NAS_DISCOVER v1"
                    .getBytes(StandardCharsets.UTF_8);
            java.util.Set<String> targets = new java.util.LinkedHashSet<>();
            targets.add("255.255.255.255");
            targets.addAll(localIPv4Addresses(true));
            sendDiscover(socket, payload, targets);
            long start = System.currentTimeMillis();
            long deadline = start + 2000;
            boolean resent = false;
            byte[] buf = new byte[4096];
            while (System.currentTimeMillis() < deadline) {
                socket.setSoTimeout((int) Math.max(50,
                        Math.min(300, deadline - System.currentTimeMillis())));
                DatagramPacket packet = new DatagramPacket(buf, buf.length);
                try {
                    socket.receive(packet);
                } catch (SocketTimeoutException e) {
                    // 中途补发一次，防首包丢失
                    if (!resent && System.currentTimeMillis() - start >= 700) {
                        resent = true;
                        try {
                            sendDiscover(socket, payload, targets);
                        } catch (Exception ignored) {
                        }
                    }
                    continue;
                }
                String ip = packet.getAddress() == null ? ""
                        : packet.getAddress().getHostAddress();
                if (ip == null || !isPrivateIPv4(ip)) continue;
                try {
                    JSONObject o = new JSONObject(new String(packet.getData(),
                            packet.getOffset(), packet.getLength(),
                            StandardCharsets.UTF_8));
                    if ("family-nas".equals(o.optString("service"))) {
                        found.put(ip, o);
                    }
                } catch (Exception ignored) {
                    // 非本协议的广播包，忽略
                }
            }
        } catch (Exception ignored) {
            // 广播失败时由子网扫描兜底
        } finally {
            if (socket != null) socket.close();
            if (lock != null && lock.isHeld()) {
                try {
                    lock.release();
                } catch (Exception ignored) {
                }
            }
        }
        return found;
    }

    private void sendDiscover(DatagramSocket socket, byte[] payload,
                              java.util.Set<String> targets) throws Exception {
        for (String target : targets) {
            socket.send(new DatagramPacket(payload, payload.length,
                    InetAddress.getByName(target), 8767));
        }
    }

    /** 子网扫描兜底：并发扫本机 /24 网段的 :8766/api/discover（只扫私有网段）。 */
    private java.util.Map<String, JSONObject> subnetScanHosts() {
        java.util.Map<String, JSONObject> found =
                java.util.Collections.synchronizedMap(new java.util.LinkedHashMap<>());
        java.util.List<String> mine = localIPv4Addresses(false);
        java.util.Set<String> prefixes = new java.util.LinkedHashSet<>();
        for (String ip : mine) {
            int dot = ip.lastIndexOf('.');
            if (dot > 0) prefixes.add(ip.substring(0, dot + 1));
        }
        if (prefixes.isEmpty()) return new java.util.LinkedHashMap<>();
        ExecutorService pool = Executors.newFixedThreadPool(32);
        java.util.List<java.util.concurrent.Future<?>> futures =
                new java.util.ArrayList<>();
        for (String prefix : prefixes) {
            for (int i = 1; i <= 254; i++) {
                String host = prefix + i;
                if (mine.contains(host)) continue;
                futures.add(pool.submit(() -> {
                    JSONObject o = fetchDiscover(host);
                    if (o != null) found.put(host, o);
                }));
            }
        }
        pool.shutdown();
        try {
            pool.awaitTermination(20, java.util.concurrent.TimeUnit.SECONDS);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
        synchronized (found) {
            return new java.util.LinkedHashMap<>(found);
        }
    }

    /** 裸连 GET /api/discover（不带任何令牌头，避免把令牌发给局域网里每台设备）。 */
    private JSONObject fetchDiscover(String ip) {
        try {
            HttpURLConnection c = (HttpURLConnection) new URL(
                    "http://" + ip + ":8766/api/discover").openConnection();
            c.setConnectTimeout(400);
            c.setReadTimeout(600);
            int code = c.getResponseCode();
            if (code != 200) {
                c.disconnect();
                return null;
            }
            String body = new String(readAllBytesCompat(c.getInputStream()),
                    StandardCharsets.UTF_8);
            c.disconnect();
            JSONObject o = new JSONObject(body);
            return "family-nas".equals(o.optString("service")) ? o : null;
        } catch (Exception e) {
            return null;
        }
    }

    /** 本机私有 IPv4 地址（wantBroadcast 时返回对应子网广播地址），不含回环。 */
    private java.util.List<String> localIPv4Addresses(boolean wantBroadcast) {
        java.util.Set<String> out = new java.util.LinkedHashSet<>();
        try {
            java.util.Enumeration<NetworkInterface> ifs =
                    NetworkInterface.getNetworkInterfaces();
            while (ifs != null && ifs.hasMoreElements()) {
                NetworkInterface ni = ifs.nextElement();
                try {
                    if (!ni.isUp() || ni.isLoopback()) continue;
                } catch (Exception e) {
                    continue;
                }
                for (InterfaceAddress ia : ni.getInterfaceAddresses()) {
                    InetAddress addr = ia.getAddress();
                    if (!(addr instanceof Inet4Address)) continue;
                    String ip = addr.getHostAddress();
                    if (ip == null || !isPrivateIPv4(ip)
                            || ip.startsWith("127.")) continue;
                    if (wantBroadcast) {
                        InetAddress b = ia.getBroadcast();
                        if (b != null && b.getHostAddress() != null) {
                            out.add(b.getHostAddress());
                        }
                    } else {
                        out.add(ip);
                    }
                }
            }
        } catch (Exception ignored) {
        }
        return new java.util.ArrayList<>(out);
    }

    private boolean isPrivateIPv4(String ip) {
        String[] parts = ip.split("\\.");
        if (parts.length != 4) return false;
        try {
            int a = Integer.parseInt(parts[0]);
            int b = Integer.parseInt(parts[1]);
            return a == 10 || a == 127 || (a == 172 && b >= 16 && b <= 31)
                    || (a == 192 && b == 168);
        } catch (NumberFormatException e) {
            return false;
        }
    }

    /**
     * 管理员下发组网配置到小主机：POST 当前家庭服务器地址的 /api/admin/config，
     * 机主令牌填了才带 X-Agent-Token（首次配置可留空）。
     */
    private void pushAdminConfigToHost() {
        String base0 = normalizeServerUrl(serverInput.getText().toString());
        new AlertDialog.Builder(this).setTitle("确认下发到这台小主机？")
            .setMessage("目标：" + (base0.isEmpty() ? "未填地址" : base0) + "\n请核对这是你自己的小主机，确认后再下发组网机密。")
            .setNegativeButton("取消", null)
            .setPositiveButton("确认下发", (d,w) -> doPushAdminConfigToHost()).show();
    }
    private void doPushAdminConfigToHost() {
        String base = normalizeServerUrl(serverInput.getText().toString());
        if (base.isEmpty()) {
            Toast.makeText(this, "请先填家庭服务器地址，或点“自动查找小主机”",
                    Toast.LENGTH_LONG).show();
            return;
        }
        String key = authKeyInput.getText().toString().trim();
        String control = controlInput.getText().toString().trim();
        String ownerToken = ownerTokenInput.getText().toString().trim();
        String setupCode = setupCodeInput == null ? "" : setupCodeInput.getText().toString().trim();
        if (key.isEmpty()) {
            Toast.makeText(this, "请先填 Tailscale 机密，再下发到小主机",
                    Toast.LENGTH_LONG).show();
            return;
        }
        if (!control.isEmpty() && !control.startsWith("https://")) {
            Toast.makeText(this, "控制面地址应为 https:// 开头或留空",
                    Toast.LENGTH_LONG).show();
            return;
        }
        if (pushAdminBtn != null) {
            pushAdminBtn.setEnabled(false);
            pushAdminBtn.setText("正在下发到小主机…");
        }
        String target = base;
        io.execute(() -> {
            String msg;
            boolean ok = false;
            try {
                HttpURLConnection c = (HttpURLConnection) new URL(
                        target + "/api/admin/config").openConnection();
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(5000);
                c.setRequestProperty("Content-Type", "application/json");
                if (!ownerToken.isEmpty()) {
                    c.setRequestProperty("X-Agent-Token", ownerToken);
                }
                JSONObject body = new JSONObject()
                        .put("auth_key", key).put("control_url", control).put("setup_code", setupCode);
                try (OutputStream out = c.getOutputStream()) {
                    out.write(body.toString().getBytes(StandardCharsets.UTF_8));
                }
                int code = c.getResponseCode();
                InputStream in = code >= 200 && code < 300
                        ? c.getInputStream() : c.getErrorStream();
                String resp = in == null ? "" : new String(readAllBytesCompat(in),
                        StandardCharsets.UTF_8);
                c.disconnect();
                JSONObject r = null;
                try {
                    r = new JSONObject(resp);
                } catch (Exception ignored) {
                }
                ok = code >= 200 && code < 300 && r != null && r.optBoolean("ok");
                if (ok) {
                    msg = r.optBoolean("restart_required")
                            ? "已下发到小主机，正在自动重连"
                            : "已下发到小主机，小主机将连接组网…";
                } else {
                    String err = r == null ? "" : r.optString("error", "").trim();
                    msg = "下发失败：" + (err.isEmpty() ? "小主机返回 " + code : err);
                    if ((code == 401 || code == 403) && ownerToken.isEmpty()) {
                        msg += "（已配置过的小主机改配置需填机主令牌）";
                    }
                }
            } catch (Exception e) {
                msg = "下发失败：连不上小主机，请确认地址正确、"
                        + "与小主机连同一 WiFi 且小主机已开机";
            }
            boolean success = ok;
            String m = msg;
            handler.post(() -> {
                if (pushAdminBtn != null) {
                    pushAdminBtn.setEnabled(true);
                    pushAdminBtn.setText("下发组网配置到小主机");
                }
                if (success) {
                    // 下发用的地址与控制面一并保存，机密与机主令牌不留明文
                    if (!target.equals(serverBase())) lastMsgId = 0;
                    serverInput.setText(target);
                    getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                            .putString(KEY_SERVER, target)
                            .putString("ts_control_url", control).apply();
                    authKeyInput.setText("");
                    ownerTokenInput.setText(""); if (setupCodeInput != null) setupCodeInput.setText("");
                    checkChatConnection();
                }
                Toast.makeText(this, m, Toast.LENGTH_LONG).show();
            });
        });
    }

    // ---------- agent 启停与状态轮询 ----------

    private boolean agentBinaryExists() {
        return new File(getApplicationInfo().nativeLibraryDir,
                "libnasagent.so").exists();
    }

    private void toggleAgent() {
        Intent i = new Intent(this, AgentService.class);
        if (AgentService.isRunning()) {
            i.setAction(AgentService.ACTION_STOP);
            startService(i);
            startRequestedAt = 0;
            statusView.setText("本机组网服务已停止");
            agentHostname = "";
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
            startRequestedAt = System.currentTimeMillis();
            statusReceived = false;
            statusView.setText("本机组网服务正在启动…");
        }
        handler.postDelayed(this::refreshButtons, 800);
    }

    private void refreshButtons() {
        boolean running = AgentService.isRunning();
        startStopBtn.setText(running ? "停止本机组网服务" : "启动本机组网服务");
        startStopBtn.setBackground(roundBg(
                running ? Color.parseColor("#B00020") : GREEN, 10));
        if (!running && !agentBinaryExists() && startRequestedAt == 0) {
            statusView.setText("缺少本机架构（" + Build.SUPPORTED_ABIS[0]
                    + "）的 agent 组件，请安装完整版 APK");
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
        HttpURLConnection c = null;
        try {
            c = (HttpURLConnection) new URL(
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
            boolean failed = o.optBoolean("failed", false);
            boolean needActivation = o.optBoolean("need_activation", false);
            handler.post(() -> {
                statusReceived = true;
                if (needActivation) {
                    statusView.setText("未配置组网：请在管理员选项填自己 Tailscale 机密");
                } else if (failed) {
                    statusView.setText("连接失败，请检查网络后重试");
                } else if (!status.isEmpty()) {
                    statusView.setText(status);
                } else if (!hostname.isEmpty()) {
                    statusView.setText("本机组网已连接");
                }
                if (!hostname.isEmpty()) agentHostname = hostname;
                refreshButtons();
            });
        } catch (Exception ignored) {
            // agent 未启动或端口未就绪；若已点启动则做超时/秒退检测
            handler.post(this::checkStartTimeout);
        } finally {
            if (c != null) c.disconnect();
        }
    }

    /** 启动后 15 秒仍无 /uistatus，或进程已退出，显示明确错误。 */
    private void checkStartTimeout() {
        if (startRequestedAt == 0 || statusReceived) return;
        String err = AgentService.lastError();
        if (!err.isEmpty() && !AgentService.isRunning()) {
            statusView.setText("启动失败：" + err);
            startRequestedAt = 0;
            refreshButtons();
            return;
        }
        if (System.currentTimeMillis() - startRequestedAt > START_TIMEOUT_MS) {
            statusView.setText(AgentService.isRunning()
                    ? "启动超时：agent 在运行但本地界面无响应，请点停止后重试"
                    : "启动超时：agent 未能启动（本机架构 "
                            + Build.SUPPORTED_ABIS[0] + "），请安装完整版 APK 后重试");
            startRequestedAt = 0;
            refreshButtons();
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
        if (recording) finishRecording(true);
        polling = false;
        handler.removeCallbacks(poll);
        super.onPause();
    }

    @Override
    protected void onDestroy() {
        handler.removeCallbacksAndMessages(null);
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        if (recording) finishRecording(true);
        if (player != null) { player.release(); player = null; }
        io.shutdownNow();
        super.onDestroy();
    }
}
