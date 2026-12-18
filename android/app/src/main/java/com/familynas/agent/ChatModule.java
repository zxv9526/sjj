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
/** 模块：ChatModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class ChatModule extends CallModule {
    protected LinearLayout buildChatPage() {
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

    protected void addSystemMsg(String s) {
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

    protected void maybeDivider(long ms) {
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
    protected TextView addBubble(String name, String body, boolean mine) {
        return addBubble(name, body, mine, System.currentTimeMillis());
    }

    protected TextView addBubble(String name, String body, boolean mine, long ms) {
        return addBubble(name, body, mine, ms, null);
    }

    protected TextView addBubble(String name, String body, boolean mine, long ms,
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

    protected void scrollToBottom() {
        msgScroll.post(() -> msgScroll.fullScroll(View.FOCUS_DOWN));
    }

    protected void setChatConn(boolean ok, String label) {
        chatConnected = ok;
        chatConnView.setText(label);
        chatConnView.setTextColor(ok ? GREEN : Color.parseColor("#B00020"));
    }


    protected String mySenderName() {
        String n = pref(KEY_NAME);
        return n.isEmpty() ? "机主" : n;
    }

    protected void pollMessages() {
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
    protected void checkChatConnection() {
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

    protected void sendMessage() {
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

    protected void doSend(String body, TextView status) {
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
    protected boolean postMessage(String base, String body) {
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

    protected void clearQuote() {
        quotedName = "";
        quotedBody = "";
        if (quoteBar != null) quoteBar.setVisibility(View.GONE);
    }

    /** 搜索过滤：只显示名字或内容含关键词的消息，空关键词恢复全部。 */
    protected void filterMessages(String keyword) {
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

}
