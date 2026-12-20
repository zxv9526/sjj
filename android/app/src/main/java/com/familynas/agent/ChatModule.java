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
        page.setBackgroundColor(cChatBg);

        LinearLayout header = new LinearLayout(this);
        header.setOrientation(LinearLayout.VERTICAL);
        header.setBackgroundColor(cCard);
        LinearLayout titleRow = new LinearLayout(this);
        titleRow.setOrientation(LinearLayout.HORIZONTAL);
        titleRow.setGravity(Gravity.CENTER_VERTICAL);
        TextView title = pageTitle("家庭聊天");
        title.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        titleRow.addView(title);
        TextView voiceCallBtn = text("📞\n开发中", 20, GREEN, true);
        voiceCallBtn.setTextSize(12); // 图标下加小字标注开发中
        voiceCallBtn.setMinHeight(dp(TOUCH_MIN));
        voiceCallBtn.setGravity(Gravity.CENTER);
        voiceCallBtn.setPadding(dp(10), dp(12), dp(2), dp(12));
        voiceCallBtn.setContentDescription("语音通话（开发中）");
        voiceCallBtn.setOnClickListener(v -> showCallPlaceholder(false));
        titleRow.addView(voiceCallBtn);
        TextView videoCallBtn = text("📹\n开发中", 20, GREEN, true);
        videoCallBtn.setTextSize(12);
        videoCallBtn.setMinHeight(dp(TOUCH_MIN));
        videoCallBtn.setGravity(Gravity.CENTER);
        videoCallBtn.setPadding(dp(8), dp(12), dp(2), dp(12));
        videoCallBtn.setContentDescription("视频通话（开发中）");
        videoCallBtn.setOnClickListener(v -> showCallPlaceholder(true));
        titleRow.addView(videoCallBtn);
        TextView searchBtn = text("🔍 搜索", 15, GREEN, true);
        searchBtn.setMinHeight(dp(TOUCH_MIN));
        searchBtn.setGravity(Gravity.CENTER);
        searchBtn.setPadding(dp(12), dp(12), dp(20), dp(12));
        searchBtn.setOnClickListener(v -> {
            boolean show = searchBar.getVisibility() != View.VISIBLE;
            searchBar.setVisibility(show ? View.VISIBLE : View.GONE);
            if (!show) { searchInput.setText(""); filterMessages(""); }
        });
        titleRow.addView(searchBtn);
        header.addView(titleRow);
        // 连接状态大卡片：一眼看清在线/离线，整卡可点进设置处理
        connCard = new LinearLayout(this);
        connCard.setOrientation(LinearLayout.HORIZONTAL);
        connCard.setGravity(Gravity.CENTER_VERTICAL);
        connCard.setPadding(dp(16), dp(12), dp(16), dp(12));
        LinearLayout.LayoutParams cclp = matchWrap(0);
        cclp.leftMargin = dp(16); cclp.rightMargin = dp(16);
        cclp.bottomMargin = dp(12);
        connCard.setLayoutParams(cclp);
        connCard.setMinimumHeight(dp(64));
        connDot = text("●", 18, 0xFFE65100, true);
        connDot.setGravity(Gravity.CENTER);
        connCard.addView(connDot);
        LinearLayout connCol = new LinearLayout(this);
        connCol.setOrientation(LinearLayout.VERTICAL);
        connCol.setPadding(dp(12), 0, 0, 0);
        connCol.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        connTitle = text("小主机未连接", SP_HEAD, 0xFFE65100, true);
        connCol.addView(connTitle);
        chatConnView = text("未连接家庭服务器", SP_SUB, cSub, false);
        connCol.addView(chatConnView);
        connCard.addView(connCol);
        TextView connArrow = text("设置 ›", SP_SUB, cSub, true);
        connCard.addView(connArrow);
        connCard.setOnClickListener(v -> showPage(4));
        header.addView(connCard);
        // 未连接时的两个出口：再试一次 / 找客服帮忙（连上自动隐藏）
        connActionRow = new LinearLayout(this);
        connActionRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams arlp = matchWrap(0);
        arlp.leftMargin = dp(16); arlp.rightMargin = dp(16);
        arlp.bottomMargin = dp(12);
        connActionRow.setLayoutParams(arlp);
        Button connRetryBtn = button("再试一次", GREEN, Color.WHITE);
        connRetryBtn.setLayoutParams(new LinearLayout.LayoutParams(
                0, dp(52), 1f));
        connRetryBtn.setOnClickListener(v -> checkChatConnection());
        connActionRow.addView(connRetryBtn);
        Button connHelpBtn = button("找客服帮忙", cCard, GREEN);
        LinearLayout.LayoutParams chlp = new LinearLayout.LayoutParams(
                0, dp(52), 1f);
        chlp.leftMargin = dp(12);
        connHelpBtn.setLayoutParams(chlp);
        connHelpBtn.setOnClickListener(v -> showFailureHelp(
                "连接小主机", connLabel, this::checkChatConnection));
        connActionRow.addView(connHelpBtn);
        header.addView(connActionRow);
        // 常用大按钮：一点直达，不埋在文件页/设置里；通话诚实标开发中
        LinearLayout quickRow = new LinearLayout(this);
        quickRow.setOrientation(LinearLayout.HORIZONTAL);
        LinearLayout.LayoutParams qrlp = matchWrap(0);
        qrlp.leftMargin = dp(16); qrlp.rightMargin = dp(16);
        qrlp.bottomMargin = dp(12);
        quickRow.setLayoutParams(qrlp);
        quickRow.addView(quickBtn("🖼", "发照片", v -> pickMedia(true)));
        quickRow.addView(quickBtn("👀", "看照片", v -> openPhotos()));
        quickRow.addView(quickBtn("📹", "视频通话\n开发中",
                v -> showCallPlaceholder(true)));
        quickRow.addView(quickBtn("💾", "备份", v -> openBackup()));
        header.addView(quickRow);
        setChatConn(false, "未连接家庭服务器"); // 初始离线橙态，连上后变绿
        searchBar = new LinearLayout(this);
        searchBar.setOrientation(LinearLayout.HORIZONTAL);
        searchBar.setGravity(Gravity.CENTER_VERTICAL);
        searchBar.setPadding(dp(14), 0, dp(14), dp(12));
        searchBar.setVisibility(View.GONE);
        searchInput = new EditText(this);
        searchInput.setHint("搜索聊天记录（内容或名字）");
        searchInput.setTextSize(SP_BODY);
        searchInput.setSingleLine(true);
        searchInput.setBackground(roundBg(cBg, 8));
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
        TextView clearBtn = text("清除", 15, cSub, false);
        clearBtn.setMinHeight(dp(TOUCH_MIN));
        clearBtn.setGravity(Gravity.CENTER);
        clearBtn.setPadding(dp(12), dp(10), dp(4), dp(10));
        clearBtn.setOnClickListener(v -> searchInput.setText(""));
        searchBar.addView(clearBtn);
        searchHitsView = text("", SP_SUB, cSub, false);
        searchHitsView.setGravity(Gravity.CENTER);
        searchBar.addView(searchHitsView);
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
        inputRow.setBackgroundColor(cCard);
        inputRow.setPadding(dp(12), dp(8), dp(12), dp(8));

        Button plusBtn = new Button(this);
        plusBtn.setText("＋");
        plusBtn.setTextSize(22);
        plusBtn.setTextColor(cText);
        plusBtn.setBackground(roundBg(cBg, 8));
        LinearLayout.LayoutParams plp = new LinearLayout.LayoutParams(dp(52), dp(48));
        plp.rightMargin = dp(8);
        plusBtn.setLayoutParams(plp);
        plusBtn.setOnClickListener(v -> showAttachMenu());
        inputRow.addView(plusBtn);

        msgInput = new EditText(this);
        msgInput.setHint("长按录制语音聊天，点击输入文本");
        msgInput.setTextSize(SP_BODY);
        msgInput.setBackground(roundBg(cBg, 8));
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
        sendBtn.setTextSize(SP_BODY);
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
        quoteBar.setBackgroundColor(cInput);
        quoteBar.setPadding(dp(14), dp(8), dp(14), dp(8));
        quoteBar.setVisibility(View.GONE);
        quoteView = text("", 13, cSub, false);
        quoteView.setMaxLines(2);
        quoteView.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        quoteBar.addView(quoteView);
        TextView quoteCancel = text("✕", 16, cSub, true);
        quoteCancel.setMinHeight(dp(TOUCH_MIN));
        quoteCancel.setMinWidth(dp(TOUCH_MIN));
        quoteCancel.setGravity(Gravity.CENTER);
        quoteCancel.setPadding(dp(12), dp(6), dp(4), dp(6));
        quoteCancel.setOnClickListener(v -> clearQuote());
        quoteBar.addView(quoteCancel);
        page.addView(quoteBar);
        page.addView(inputRow);
        return page;
    }

    /** 常用大按钮：图标+粗字，等宽四格，整格可点。 */
    protected TextView quickBtn(String icon, String label,
                                View.OnClickListener click) {
        TextView b = text(icon + "\n" + label, SP_HEAD, cText, true);
        b.setGravity(Gravity.CENTER);
        b.setBackground(roundBg(cBg, RADIUS_CARD));
        b.setMinHeight(dp(72));
        b.setPadding(dp(4), dp(10), dp(4), dp(10));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                0, LinearLayout.LayoutParams.WRAP_CONTENT, 1f);
        lp.leftMargin = dp(4); lp.rightMargin = dp(4);
        b.setLayoutParams(lp);
        b.setContentDescription(label.replace("\n", "，"));
        b.setOnClickListener(click);
        return b;
    }

    protected void addSystemMsg(String s) {
        if (msgList == null) return;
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

    /** 兼容旧调用：建一条本机条目并渲染，返回状态 TextView。 */
    protected TextView addBubble(String name, String body, boolean mine) {
        return addBubble(name, body, mine, System.currentTimeMillis());
    }

    protected TextView addBubble(String name, String body, boolean mine, long ms) {
        return addBubble(name, body, mine, ms, null);
    }

    protected TextView addBubble(String name, String body, boolean mine, long ms,
                               Runnable onBubbleClick) {
        ChatEntry e = new ChatEntry();
        e.localId = java.util.UUID.randomUUID().toString();
        e.from = name == null ? "" : name;
        e.text = body == null ? "" : body;
        e.serverText = e.text;
        e.unixMs = ms;
        e.mine = mine;
        e.state = mine ? "local" : "sent";
        chatEntries.add(e);
        renderEntry(e, onBubbleClick);
        trimChatEntries();
        return e.statusView;
    }

    /** 把一条条目渲染成气泡（新消息、缓存恢复共用）；状态行绑回 entry。 */
    protected void renderEntry(ChatEntry e, Runnable onBubbleClick) {
        String name = e.from;
        String body = e.text;
        boolean mine = e.mine;
        long ms = e.unixMs > 0 ? e.unixMs : System.currentTimeMillis();
        maybeDivider(ms);
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setGravity(mine ? Gravity.END : Gravity.START);
        String time = new SimpleDateFormat("HH:mm", Locale.CHINA).format(new Date(ms));
        TextView meta = text(mine ? time : name + "  " + time, 12, cSub, false);
        meta.setPadding(dp(4), 0, dp(4), dp(3));
        col.addView(meta);
        TextView bubble = text(body, SP_BODY, mine ? DARK : cText, false);
        bubble.setBackground(roundBg(mine ? 0xFF95EC69 : cCard, RADIUS_INPUT));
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
        if (onBubbleClick != null) {
            bubble.setOnClickListener(v -> onBubbleClick.run());
        } else if (!e.mediaId.isEmpty()) {
            // 缓存恢复的媒体消息：点气泡重新下载打开
            final String mediaId = e.mediaId, kind = e.kind, mediaName = e.mediaName;
            bubble.setOnClickListener(v -> openRemoteMedia(mediaId, kind, mediaName));
        }
        col.addView(bubble);
        TextView status = null;
        if (mine) {
            status = text("", 12, cSub, false);
            status.setPadding(dp(4), dp(3), dp(4), 0);
            col.addView(status);
        }
        e.statusView = status;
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
    }

    /** 渲染条目上限：只裁最旧的已确认消息，待发送/失败的本机消息永不裁。 */
    protected void trimChatEntries() {
        while (chatEntries.size() > 500) {
            ChatEntry first = chatEntries.get(0);
            if (!"sent".equals(first.state)) break;
            chatEntries.remove(0);
            if (!recordRows.isEmpty()) {
                View row = recordRows.remove(0);
                if (msgList != null) msgList.removeView(row);
            }
            if (!recordTexts.isEmpty()) recordTexts.remove(0);
        }
    }

    /** 服务器切换/服务端数据重置时清掉全部聊天状态（含落盘缓存）。 */
    @Override
    protected void clearChatState() {
        chatEntries.clear();
        seenMsgIds.clear();
        recordRows.clear();
        recordTexts.clear();
        lastMsgId = 0;
        lastDividerMs = 0;
        if (msgList != null) msgList.removeAllViews();
        persistChatCache();
    }

    // ---------- 消息缓存持久化 ----------
    // filesDir/chat-cache.json：{v,server,last_msg_id,entries[]}。
    // 最近 300 条已确认 + 全部未确认本机消息；重启恢复气泡与游标，
    // 轮询只拉游标之后的新消息，不再全量重拉、不重复渲染。
    // 写盘走进程级单线程 + 临时文件 rename，Activity 销毁也不丢最后一笔。

    private static final java.util.concurrent.ExecutorService CACHE_IO =
            Executors.newSingleThreadExecutor();
    private static final java.util.concurrent.atomic.AtomicLong CACHE_GEN =
            new java.util.concurrent.atomic.AtomicLong();

    protected void persistChatCache() {
        final String server = serverBase();
        final long cursor = lastMsgId;
        final org.json.JSONArray arr = new org.json.JSONArray();
        int sentKept = 0;
        for (int i = chatEntries.size() - 1; i >= 0; i--) {
            if ("sent".equals(chatEntries.get(i).state)) sentKept++;
        }
        int sentSkip = Math.max(0, sentKept - 300);
        int localTotal = 0;
        for (ChatEntry e : chatEntries) {
            if (!"sent".equals(e.state)) localTotal++;
        }
        int localSkip = Math.max(0, localTotal - 100);
        try {
            for (ChatEntry e : chatEntries) {
                if ("sent".equals(e.state)) {
                    if (sentSkip > 0) { sentSkip--; continue; }
                } else if (localSkip > 0) {
                    localSkip--;
                    continue;
                }
                JSONObject o = new JSONObject();
                o.put("id", e.id);
                o.put("local_id", e.localId);
                o.put("client_msg_id", e.clientMsgId);
                o.put("member_id", e.memberId);
                o.put("from", e.from);
                o.put("text", e.text);
                o.put("server_text", e.serverText);
                o.put("kind", e.kind);
                o.put("media_id", e.mediaId);
                o.put("media_name", e.mediaName);
                o.put("unix_ms", e.unixMs);
                o.put("mine", e.mine);
                o.put("state", e.state);
                arr.put(o);
            }
        } catch (Exception ignored) {
            return;
        }
        final long gen = CACHE_GEN.incrementAndGet();
        final java.io.File dir = getFilesDir();
        CACHE_IO.execute(() -> {
            if (gen != CACHE_GEN.get()) return; // 已有更新的快照，旧的丢弃
            try {
                JSONObject root = new JSONObject();
                root.put("v", 1);
                root.put("server", server);
                root.put("last_msg_id", cursor);
                root.put("entries", arr);
                java.io.File tmp = new java.io.File(dir, "chat-cache.json.tmp");
                try (FileOutputStream out = new FileOutputStream(tmp)) {
                    out.write(root.toString().getBytes(StandardCharsets.UTF_8));
                    out.getFD().sync();
                }
                java.io.File dst = new java.io.File(dir, "chat-cache.json");
                if (!tmp.renameTo(dst)) {
                    // rename 失败（极少见）退化为直接覆盖写
                    try (FileOutputStream out = new FileOutputStream(dst)) {
                        out.write(root.toString().getBytes(StandardCharsets.UTF_8));
                    }
                    //noinspection ResultOfMethodCallIgnored
                    tmp.delete();
                }
            } catch (Exception ignored) {
                // 缓存写失败不影响聊天本身，下次状态变化会再写
            }
        });
    }

    /**
     * 启动时恢复缓存：服务器地址一致才恢复（换了服务器的旧缓存不用）。
     * 返回是否渲染了任何历史消息。未确认的本机消息恢复为失败态可重发；
     * 若其实已送达服务端，随后轮询会按原文对账改成已发送，不会重复。
     */
    protected boolean loadChatCache() {
        try {
            java.io.File f = new java.io.File(getFilesDir(), "chat-cache.json");
            if (!f.exists() || f.length() == 0 || f.length() > 4L * 1024 * 1024) {
                return false;
            }
            String body;
            try (FileInputStream in = new FileInputStream(f)) {
                body = new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
            }
            JSONObject root = new JSONObject(body);
            // 缓存属于同一台小主机即可恢复：双地址（局域网/组网）任一都算
            if (!isKnownServerBase(root.optString("server"))) return false;
            org.json.JSONArray arr = root.optJSONArray("entries");
            if (arr == null) return false;
            lastMsgId = Math.max(0, root.optLong("last_msg_id"));
            boolean any = false;
            bulkRendering = true;
            for (int i = 0; i < arr.length(); i++) {
                JSONObject o = arr.optJSONObject(i);
                if (o == null) continue;
                ChatEntry e = new ChatEntry();
                e.id = o.optLong("id");
                e.localId = o.optString("local_id");
                // 旧缓存无 client_msg_id：用 local_id 兜底，重启后重发
                // 仍复用同一个幂等 id，不会换新 id 把去重打穿
                e.clientMsgId = o.optString("client_msg_id", e.localId);
                e.memberId = o.optString("member_id");
                e.from = o.optString("from");
                e.text = o.optString("text");
                e.serverText = o.optString("server_text", e.text);
                e.kind = o.optString("kind");
                e.mediaId = o.optString("media_id");
                e.mediaName = o.optString("media_name");
                e.unixMs = o.optLong("unix_ms");
                e.mine = o.optBoolean("mine");
                e.state = o.optString("state", "sent");
                if (e.id > 0) {
                    e.state = "sent";
                    seenMsgIds.add(e.id);
                    // 不用条目 id 抬游标：POST 对账的 id 可能大于游标，
                    // 中间还有家人消息没拉，抬了就会永久跳过它们；
                    // 游标只信落盘的 last_msg_id，重复消息靠 seenMsgIds 去重
                } else if ("sending".equals(e.state)) {
                    e.state = "failed"; // 发送途中被杀：送达与否未知，按未确认处理
                }
                chatEntries.add(e);
                renderEntry(e, null);
                if (e.mine && e.statusView != null) {
                    if ("failed".equals(e.state)) {
                        boolean isText = e.kind.isEmpty() || "text".equals(e.kind);
                        e.statusView.setText(isText
                                ? "发送未确认，点这里重发"
                                : "未发送（重启后请重新发送）");
                        e.statusView.setTextColor(cDanger);
                        if (isText) {
                            e.statusView.setOnClickListener(v -> doSend(e));
                        }
                    } else if ("local".equals(e.state)) {
                        e.statusView.setText("未连接，仅本机预览");
                    } else if ("sent".equals(e.state)) {
                        e.statusView.setText("已发送");
                    }
                }
                any = true;
            }
            bulkRendering = false;
            trimChatEntries();
            scrollToBottom();
            return any;
        } catch (Exception e) {
            bulkRendering = false;
            // 缓存损坏：从零开始全量拉取，不崩溃
            chatEntries.clear();
            seenMsgIds.clear();
            recordRows.clear();
            recordTexts.clear();
            lastMsgId = 0;
            if (msgList != null) msgList.removeAllViews();
            return false;
        }
    }

    private boolean bulkRendering;

    protected void scrollToBottom() {
        if (msgScroll == null || bulkRendering) return;
        msgScroll.post(() -> msgScroll.fullScroll(View.FOCUS_DOWN));
    }

    protected void setChatConn(boolean ok, String label) {
        if (label == null) label = "";
        chatConnected = ok;
        connOk = ok;
        connLabel = label;
        if (chatConnView != null) {
            chatConnView.setText(label);
            chatConnView.setTextColor(cSub);
        }
        // 顶部大卡片：在绿/离线橙，标题先行、说明跟随 label
        if (connCard != null) {
            int accent = ok ? GREEN : (darkMode ? 0xFFFFAB73 : 0xFFE65100);
            int bg = ok ? cNavSel : (darkMode ? 0xFF3D2408 : 0xFFFFF1E6);
            connCard.setBackground(roundBg(bg, RADIUS_CARD));
            if (connDot != null) connDot.setTextColor(accent);
            if (connTitle != null) {
                // 401/403 是小主机在线但没通过验证，标题不能写“未连接”
                // 误导用户去查开机/WiFi；label 前缀由 connErrorLabel 固定
                // 状态大卡只说一句话下一步，细节在副标题 label 里
                String title = ok ? "已连接，可以发照片了"
                        : label.startsWith("身份验证没通过")
                                || label.startsWith("还没加入家庭")
                                ? "小主机在线，还没通过验证"
                        : label.startsWith("小主机拒绝了请求")
                                ? "小主机拒绝了连接"
                        : serverBase().isEmpty()
                                ? "还没连接小主机，点这里去设置"
                        : "连不上小主机，请检查电源和 WiFi";
                connTitle.setText(title);
                connTitle.setTextColor(accent);
            }
        }
        if (connActionRow != null) {
            connActionRow.setVisibility(ok ? View.GONE : View.VISIBLE);
        }
        // 顶部断线横幅只在非聊天页显示：聊天页已有状态卡，不重复提示
        updateConnBanner();
    }


    protected String mySenderName() {
        String n = pref(KEY_NAME);
        return n.isEmpty() ? "机主" : n;
    }

    /**
     * 轮询新消息（前台每 3 秒，后台不轮询）。
     * 去重/对账三层：① id 已在 seenMsgIds（POST 响应已对账或已渲染）跳过；
     * ② 自己未确认的本机消息按 client_msg_id（无回显时限时原文兜底）
     *    匹配，命中则就地改已发送不新增气泡
     *    （覆盖 POST 响应丢失、重启恢复后服务端其实已收到等情况）；
     * ③ 其余渲染新气泡。游标只按轮询顺序推进，POST 拿到的 id 不直接推进
     *    游标，避免跳过中间家人发的消息。
     */
    protected void pollMessages() {
        String base = serverBase();
        // 前台 3 秒轮询；后台（进程存活时）由 msgPollRunnable 降频到
        // 30 秒继续轮询并发通知。polling 表示前台，不再作为轮询开关。
        if (base.isEmpty() || pollingMessages || destroyed) return;
        pollingMessages = true;
        final long reqSince = lastMsgId;
        final String expectedBase = base;
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(
                        httpGet(expectedBase + "/api/messages?since=" + reqSince));
                org.json.JSONArray arr = o.optJSONArray("messages");
                handler.post(() -> {
                    pollingMessages = false;
                    // 双地址回退可能已切换生效地址，同机结果仍有效
                    if (!isKnownServerBase(expectedBase)) return;
                    // 服务端 last_id 比游标还小 = 小主机数据被重置/换了存储，
                    // id 从头编号；不清游标会永远跳过新消息
                    long serverLast = o.optLong("last_id", -1);
                    if (serverLast >= 0 && serverLast < reqSince) {
                        // 保留本机未确认消息（它们本来就不在服务端），其余清掉重拉
                        java.util.List<ChatEntry> locals =
                                new java.util.ArrayList<>();
                        for (ChatEntry e : chatEntries) {
                            if (e.id == 0 && !"sent".equals(e.state)) locals.add(e);
                        }
                        clearChatState();
                        for (ChatEntry e : locals) {
                            chatEntries.add(e);
                            renderEntry(e, null);
                            if (e.statusView != null
                                    && "failed".equals(e.state)) {
                                e.statusView.setText("发送失败，点这里重发");
                                e.statusView.setTextColor(
                                        cDanger);
                                e.statusView.setOnClickListener(v -> doSend(e));
                            }
                        }
                        persistChatCache();
                        setChatConn(true, "已连接家庭服务器");
                        handler.postDelayed(this::pollMessages, 300);
                        return;
                    }
                    setChatConn(true, "已连接家庭服务器");
                    boolean changed = false;
                    int newIncoming = 0;
                    String lastFrom = "";
                    String lastText = "";
                    if (arr != null) {
                        String myMemberId = pref(KEY_MEMBER_ID);
                        for (int i = 0; i < arr.length(); i++) {
                            JSONObject m = arr.optJSONObject(i);
                            if (m == null) continue;
                            long id = m.optLong("id");
                            if (id <= 0) continue;
                            if (id > lastMsgId) { lastMsgId = id; changed = true; }
                            if (seenMsgIds.contains(id)) continue;
                            seenMsgIds.add(id);
                            changed = true;
                            String from = m.optString("from");
                            String txt = m.optString("text");
                            String msgMemberId = memberIdOf(m);
                            String msgClientId = m.optString("client_msg_id").trim();
                            // 判断“我的消息”只认 id，不认名字相等
                            // （同名家人、配对令牌冒名都会误判）：
                            // ① client_msg_id 对上本机待确认条目；
                            // ② 服务端成员 id 与本机保存的 member_id 一致；
                            // ③ 服务端还不回这两个字段时，限时原文对账
                            //    本机刚发出的待确认条目（见 findPendingEntry）。
                            ChatEntry pending = findPendingByClientMsgId(msgClientId);
                            if (pending == null && msgClientId.isEmpty()) {
                                pending = findPendingEntry(txt,
                                        m.optString("kind"), m.optLong("unix_ms"));
                            }
                            boolean mine = pending != null
                                    || (!msgMemberId.isEmpty()
                                            && msgMemberId.equals(myMemberId));
                            if (pending != null) {
                                pending.id = id;
                                pending.memberId = msgMemberId;
                                if (!msgClientId.isEmpty()) {
                                    pending.clientMsgId = msgClientId;
                                }
                                // 对账确认是自己发的：顺带学到本机成员 id，
                                // 之后服务端带 member_id 就能直接判我的
                                learnMyMemberId(msgMemberId);
                                pending.kind = m.optString("kind", pending.kind);
                                pending.mediaId = m.optString("media_id",
                                        pending.mediaId);
                                pending.mediaName = m.optString("media_name",
                                        pending.mediaName);
                                pending.state = "sent";
                                if (pending.statusView != null) {
                                    pending.statusView.setText("已发送");
                                    pending.statusView.setTextColor(cSub);
                                    pending.statusView.setOnClickListener(null);
                                }
                            } else {
                                ChatEntry e = new ChatEntry();
                                e.id = id;
                                e.clientMsgId = msgClientId;
                                e.memberId = msgMemberId;
                                e.from = from;
                                e.text = txt;
                                e.serverText = txt;
                                e.kind = m.optString("kind");
                                e.mediaId = m.optString("media_id");
                                e.mediaName = m.optString("media_name");
                                e.unixMs = m.optLong("unix_ms");
                                e.mine = mine;
                                e.state = "sent";
                                chatEntries.add(e);
                                renderEntry(e, null);
                                if (!mine) {
                                    newIncoming++;
                                    lastFrom = from;
                                    lastText = txt;
                                    if (currentPage != 0) {
                                        setUnread(unreadCount + 1);
                                    }
                                }
                                if (mine && e.statusView != null) {
                                    e.statusView.setText("已发送");
                                }
                            }
                        }
                    }
                    if (changed) {
                        trimChatEntries();
                        persistChatCache();
                    }
                    // 后台收到家人新消息发系统通知；前台靠未读角标
                    if (!polling && newIncoming > 0) {
                        notifyNewMessages(newIncoming, lastFrom, lastText);
                    }
                    if (o.optBoolean("has_more")) {
                        handler.postDelayed(this::pollMessages, 300);
                    }
                });
            } catch (Exception e) {
                handler.post(() -> {
                    pollingMessages = false;
                    if (isKnownServerBase(expectedBase)) {
                        // 401/403 与断网分开说：前者查令牌/加入状态，
                        // 后者查开机/WiFi，不要混成一句“未连接”
                        setChatConn(false, connErrorLabel(e));
                    }
                });
            }
        });
    }

    /** 按 client_msg_id 找本机未确认条目（服务端回显该字段时精确对账）。 */
    protected ChatEntry findPendingByClientMsgId(String clientMsgId) {
        if (clientMsgId == null || clientMsgId.isEmpty()) return null;
        for (ChatEntry e : chatEntries) {
            if (e.mine && e.id == 0
                    && ("sending".equals(e.state) || "failed".equals(e.state))
                    && clientMsgId.equals(e.clientMsgId)) {
                return e;
            }
        }
        return null;
    }

    /**
     * 兼容兜底：服务端还不回 client_msg_id/member_id 时，找一条自己
     * 未确认（发送中/失败）且原文、类型相同的本机消息，FIFO。
     * 只认时间接近的（消息时间与本机发送时间差 15 分钟内；服务端没给
     * 时间时用当前时间），避免很久以前的失败条目把家人后来发的同文
     * 消息误认成自己的。服务端支持回显 client_msg_id 后此兜底不再触发。
     */
    protected ChatEntry findPendingEntry(String serverText, String kind,
                                         long msgUnixMs) {
        long refMs = msgUnixMs > 0 ? msgUnixMs : System.currentTimeMillis();
        for (ChatEntry e : chatEntries) {
            if (!e.mine || e.id != 0
                    || !("sending".equals(e.state)
                            || "failed".equals(e.state))
                    || !e.serverText.equals(serverText)) {
                continue;
            }
            String ek = e.kind == null ? "" : e.kind;
            String mk = kind == null ? "" : kind;
            boolean kindOk = ek.equals(mk)
                    || (("".equals(ek) || "text".equals(ek))
                            && ("".equals(mk) || "text".equals(mk)));
            if (!kindOk) continue;
            if (e.unixMs > 0 && Math.abs(refMs - e.unixMs) > 15L * 60 * 1000) {
                continue;
            }
            return e;
        }
        return null;
    }

    /** 探测聊天连接；结果回来时服务器已切换则丢弃，避免旧结果覆盖新状态。 */
    private boolean checkingConnection;

    protected void checkChatConnection() {
        String base = serverBase();
        if (checkingConnection) return;
        if (base.isEmpty()) {
            setChatConn(false, "未连接家庭服务器（去“设置”填写服务器地址）");
            return;
        }
        checkingConnection = true;
        ioExecute(() -> {
            // 直接探带鉴权的消息接口（since 取极大值不拉历史）：
            // /health 无鉴权，探它会把 401 误报成“已连接”。
            int code = httpProbe(base + "/api/messages?since=999999999999");
            handler.post(() -> {
                checkingConnection = false;
                if (!isKnownServerBase(base)) return;
                boolean ok = code >= 200 && code < 300;
                setChatConn(ok, ok ? "已连接家庭服务器" : connErrorLabel(code));
            });
        });
    }

    protected void sendMessage() {
        if (msgInput == null) return;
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
        ChatEntry e = new ChatEntry();
        e.localId = java.util.UUID.randomUUID().toString();
        e.clientMsgId = e.localId; // 幂等 id 与本机条目同生，重发不换
        e.from = mySenderName();
        e.text = full;
        e.serverText = full;
        e.kind = "text";
        e.unixMs = System.currentTimeMillis();
        e.mine = true;
        e.state = "local";
        chatEntries.add(e);
        renderEntry(e, null);
        trimChatEntries();
        doSend(e);
    }

    /**
     * 发送一条本机文本消息。每次发送都带 client_msg_id（条目首次发送
     * 时生成、重发与重启恢复后复用同一值），服务端按它去重后，
     * 响应丢失再重发也不会产生重复消息；服务端尚未支持去重时，
     * 靠轮询对账（client_msg_id 回显优先，原文限时兜底）防重复气泡。
     * POST 响应带服务端 message.id 就对账标记已发送；失败保留条目
     * 为失败态可重发，并立刻轮询一次先对账再等用户重发。
     */
    protected void doSend(ChatEntry e) {
        if ("sending".equals(e.state) || "sent".equals(e.state)) return;
        String base = serverBase();
        if (base.isEmpty()) {
            e.state = "local";
            if (e.statusView != null) e.statusView.setText("未连接，仅本机预览");
            persistChatCache();
            return;
        }
        ensureClientMsgId(e); // 旧缓存条目补齐；已有则复用，重发不换 id
        e.state = "sending";
        if (e.statusView != null) {
            e.statusView.setText("发送中…");
            e.statusView.setTextColor(cSub);
            e.statusView.setOnClickListener(null);
        }
        persistChatCache();
        ioExecute(() -> {
            long serverId = postMessage(base, e);
            handler.post(() -> {
                if (!chatEntries.contains(e) || !isKnownServerBase(base)) {
                    return; // 期间切换了服务器，条目已随旧状态清掉
                }
                if (serverId >= 0) {
                    if (serverId > 0) {
                        e.id = serverId;
                        seenMsgIds.add(serverId);
                        e.state = "sent";
                        if (e.statusView != null) e.statusView.setText("已发送");
                        persistChatCache();
                    }
                    // serverId==0：旧服务端没回 id，保持 sending 靠轮询原文对账
                    if (serverId == 0 && e.statusView != null) {
                        e.statusView.setText("已发送");
                    }
                    setChatConn(true, "已连接家庭服务器");
                    pollMessages();
                } else {
                    e.state = "failed";
                    // postMessage 负值编码：-401/-403 等状态码，-1 连接层失败
                    int failCode = serverId < -1 ? (int) -serverId : -1;
                    setChatConn(false, connErrorLabel(failCode));
                    if (e.statusView != null) {
                        e.statusView.setText(failCode == 401 || failCode == 403
                                ? "发送失败：没通过验证，重新加入家庭后点这里重发"
                                : "发送失败，点这里重发");
                        e.statusView.setTextColor(cDanger);
                        e.statusView.setOnClickListener(v -> doSend(e));
                    }
                    persistChatCache();
                    pollMessages(); // 响应可能丢了但服务端已收到，先对账再等用户重发
                }
            });
        });
    }

    /**
     * POST 文本消息，带 client_msg_id 幂等键（重发复用条目上的同一值；
     * 服务端需按它去重并在消息里回显，见报告的后端配合项）。
     * 返回服务端 message.id（>0）；0=成功但响应无 id；
     * 负值=失败（-状态码，如 -401；-1=连接层失败/断网）。
     */
    protected long postMessage(String base, ChatEntry entry) {
        HttpURLConnection c = null;
        try {
            c = openConn(base + "/api/messages");
            c.setRequestMethod("POST");
            c.setConnectTimeout(3000);
            c.setReadTimeout(3000);
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
            authHeaders(c);
            JSONObject o = new JSONObject();
            o.put("from", mySenderName());
            o.put("text", entry.serverText);
            o.put("client_msg_id", ensureClientMsgId(entry));
            try (OutputStream out = c.getOutputStream()) {
                out.write(o.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            InputStream in = code >= 200 && code < 300
                    ? c.getInputStream() : c.getErrorStream();
            String resp = in == null ? ""
                    : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
            if (code < 200 || code >= 300) return -code;
            try {
                JSONObject msg = new JSONObject(resp).optJSONObject("message");
                if (msg == null) return 0;
                // 回执是自己刚发的消息：服务端带成员 id 就学下来，
                // 之后轮询判“我的”直接认 id
                entry.memberId = memberIdOf(msg);
                learnMyMemberId(entry.memberId);
                return msg.optLong("id");
            } catch (Exception ignored) {
                return 0;
            }
        } catch (Exception e) {
            return -1;
        } finally {
            if (c != null) c.disconnect();
        }
    }

    protected void clearQuote() {
        quotedName = "";
        quotedBody = "";
        if (quoteBar != null) quoteBar.setVisibility(View.GONE);
    }

    /** 搜索过滤：只显示名字或内容含关键词的消息，空关键词恢复全部。 */
    protected void filterMessages(String keyword) {
        if (keyword == null) keyword = "";
        int hits = 0;
        for (int i = 0; i < recordRows.size(); i++) {
            boolean hit = keyword.isEmpty()
                    || recordTexts.get(i).toLowerCase(Locale.ROOT)
                            .contains(keyword.toLowerCase(Locale.ROOT));
            recordRows.get(i).setVisibility(hit ? View.VISIBLE : View.GONE);
            if (hit && !keyword.isEmpty()) hits++;
        }
        // 命中数显示在搜索栏里，不覆盖状态卡副标题（连接状态照常显示）
        if (searchHitsView != null) searchHitsView.setText(keyword.isEmpty()
                ? "" : "找到 " + hits + " 条");
    }

    // ---------- 文件页（占位，待小主机文件接口） ----------

}
