package com.familynas.agent;

import android.Manifest;
import android.app.AlertDialog;
import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.Intent;
import android.content.pm.PackageManager;
import android.graphics.Color;
import android.media.AudioManager;
import android.view.Gravity;
import android.view.View;
import android.webkit.JavascriptInterface;
import android.webkit.PermissionRequest;
import android.webkit.WebChromeClient;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.InputStream;
import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Set;

/**
 * 模块：真实语音/视频/多人通话（WebRTC）。
 * 信令走小主机 agent 的 /api/calls（成员令牌鉴权，见 agent/call.go），
 * 媒体走 WebView 内置 WebRTC 点对点（DTLS-SRTP 加密，多人 mesh）。
 * 页面以 https 假源站加载只为满足 getUserMedia 的安全上下文，
 * 信令不走页面 fetch、经 JavascriptInterface 桥由 Java 带令牌请求，
 * 页面本身拿不到任何令牌。继承链见 README 维护说明。
 */
abstract class CallModule extends MediaModule {
    protected static final int REQ_CALL_PERMS = 9;

    private volatile String callId = "";
    private boolean callVideo;
    private boolean callOutgoing;
    private long callStartedAt;
    private long signalSince;
    private WebView callWeb;
    private boolean callWebReady;
    private final java.util.List<String> pendingJs = new java.util.ArrayList<>();
    private TextView callStatusView;
    private AlertDialog incomingDialog;
    private String incomingId = "";
    private final Set<String> seenIncoming = new HashSet<>();
    private boolean pollingInbox;
    private boolean pollingSignals;
    private boolean muted;
    private boolean camOff;
    private boolean speakerOn;
    private Runnable pendingCallAction;
    // ICE 配置由小主机 /api/calls/ice 下发（STUN+自建 TURN）；拉不到用默认 STUN。
    private String iceServersJson =
            "[{\"urls\":\"stun:stun.l.google.com:19302\"}]";
    private String turnHint = "";
    private static final String CALL_CHANNEL_ID = "incoming_calls";
    private static final int CALL_NOTIFICATION_ID = 3;

    // ---------- 入口 ----------

    /** 聊天页/＋菜单入口：先选联系人再拨。 */
    protected void startCall(boolean video) {
        startCall(video, null);
    }

    /** invitees 非空直接拨（家庭页单人/多人勾选）；为空弹联系人选择。 */
    protected void startCall(final boolean video, List<String> invitees) {
        if (callDialog != null && callDialog.isShowing()) return;
        if (serverBase().isEmpty()) {
            showFailureHelp("通话", "还没连接小主机，先去设置连接后再打电话。", null);
            return;
        }
        if (invitees != null && !invitees.isEmpty()) {
            final List<String> targets = new ArrayList<>(invitees);
            ensureCallPerms(video, () -> createCall(video, targets));
            return;
        }
        // 拉联系人选一个（聊天页顶部/快捷按钮没有指定对象）
        final String base = serverBase();
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/api/members"));
                JSONArray arr = o.optJSONArray("members");
                final List<String> names = new ArrayList<>();
                if (arr != null) {
                    for (int i = 0; i < arr.length(); i++) {
                        JSONObject m = arr.optJSONObject(i);
                        if (m == null) continue;
                        String n = m.optString("name").trim();
                        if (!n.isEmpty() && !n.equals(mySenderName())
                                && !names.contains(n)) names.add(n);
                    }
                }
                handler.post(() -> {
                    if (names.isEmpty()) {
                        Toast.makeText(this,
                                "还没有其他联系人，家人加入家庭后就能打电话",
                                Toast.LENGTH_LONG).show();
                        return;
                    }
                    new AlertDialog.Builder(this)
                            .setTitle(video ? "视频通话给谁？" : "语音通话给谁？")
                            .setItems(names.toArray(new String[0]), (d, w) -> {
                                List<String> t = new ArrayList<>();
                                t.add(names.get(w));
                                ensureCallPerms(video, () -> createCall(video, t));
                            })
                            .setNegativeButton("取消", null)
                            .show();
                });
            } catch (Exception e) {
                handler.post(() -> showFailureHelp("通话", connErrorLabel(e),
                        () -> startCall(video)));
            }
        });
    }

    private void ensureCallPerms(boolean video, Runnable action) {
        List<String> need = new ArrayList<>();
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO)
                != PackageManager.PERMISSION_GRANTED) {
            need.add(Manifest.permission.RECORD_AUDIO);
        }
        if (video && checkSelfPermission(Manifest.permission.CAMERA)
                != PackageManager.PERMISSION_GRANTED) {
            need.add(Manifest.permission.CAMERA);
        }
        if (need.isEmpty()) { action.run(); return; }
        pendingCallAction = action;
        requestPermissions(need.toArray(new String[0]), REQ_CALL_PERMS);
    }

    @Override
    public void onRequestPermissionsResult(int req, String[] perms, int[] grants) {
        super.onRequestPermissionsResult(req, perms, grants);
        if (req != REQ_CALL_PERMS) return;
        Runnable a = pendingCallAction;
        pendingCallAction = null;
        boolean ok = grants.length > 0;
        for (int g : grants) ok &= g == PackageManager.PERMISSION_GRANTED;
        if (ok && a != null) a.run();
        else Toast.makeText(this, "没有麦克风/摄像头权限，打不了电话",
                Toast.LENGTH_LONG).show();
    }

    // ---------- 信令 HTTP ----------

    private JSONObject callPost(String path, JSONObject body) throws Exception {
        HttpURLConnection c = openConn(serverBase() + path);
        try {
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setConnectTimeout(5000);
            c.setReadTimeout(5000);
            c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
            authHeaders(c);
            JSONObject b = body == null ? new JSONObject() : body;
            if (!b.has("name")) b.put("name", mySenderName());
            try (OutputStream out = c.getOutputStream()) {
                out.write(b.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            InputStream in = code >= 200 && code < 300
                    ? c.getInputStream() : c.getErrorStream();
            String resp = in == null ? ""
                    : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
            if (code < 200 || code >= 300) throw new HttpStatusException(code);
            return resp.isEmpty() ? new JSONObject() : new JSONObject(resp);
        } finally {
            c.disconnect();
        }
    }

    private void createCall(final boolean video, final List<String> targets) {
        ioExecute(() -> {
            try {
                JSONObject body = new JSONObject();
                body.put("video", video);
                body.put("invitees", new JSONArray(targets));
                JSONObject o = callPost("/api/calls", body);
                final String id = o.optString("id");
                if (id.isEmpty()) throw new Exception("no call id");
                fetchIceThen(() -> openCallUi(id, video, targets, true));
            } catch (Exception e) {
                handler.post(() -> showFailureHelp("通话", connErrorLabel(e),
                        () -> createCall(video, targets)));
            }
        });
    }

    /** 拉 ICE 配置后回主线程继续；失败用默认 STUN，不挡通话。 */
    private void fetchIceThen(Runnable then) {
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(serverBase() + "/api/calls/ice"));
                JSONArray arr = o.optJSONArray("ice_servers");
                if (arr != null && arr.length() > 0) iceServersJson = arr.toString();
                turnHint = o.optBoolean("turn_configured") ? "" : o.optString("hint");
            } catch (Exception ignored) {
                turnHint = "未配置 TURN 中继：异地可能连不上";
            }
            handler.post(then);
        });
    }

    /** 来电系统通知：高优先级+全屏意图，锁屏/后台也能看到，点开进 App 接听。
     *  进程被杀时仍靠不到（无 FCM），不假装必达。 */
    private void notifyIncoming(String caller, boolean video, String id) {
        try {
            NotificationManager nm = getSystemService(NotificationManager.class);
            if (nm == null) return;
            if (nm.getNotificationChannel(CALL_CHANNEL_ID) == null) {
                NotificationChannel ch = new NotificationChannel(CALL_CHANNEL_ID,
                        "家庭通话来电", NotificationManager.IMPORTANCE_HIGH);
                ch.setDescription("家人语音/视频通话邀请");
                nm.createNotificationChannel(ch);
            }
            Intent open = new Intent(this, MainActivity.class);
            open.putExtra("incoming_call_id", id);
            open.addFlags(Intent.FLAG_ACTIVITY_SINGLE_TOP
                    | Intent.FLAG_ACTIVITY_CLEAR_TOP);
            PendingIntent pi = PendingIntent.getActivity(this, 3, open,
                    PendingIntent.FLAG_UPDATE_CURRENT
                            | PendingIntent.FLAG_IMMUTABLE);
            nm.notify(CALL_NOTIFICATION_ID,
                    new Notification.Builder(this, CALL_CHANNEL_ID)
                            .setContentTitle(caller + " 邀请你"
                                    + (video ? "视频" : "语音") + "通话")
                            .setContentText("点开接听")
                            .setSmallIcon(android.R.drawable.stat_sys_phone_call)
                            .setCategory(Notification.CATEGORY_CALL)
                            .setContentIntent(pi)
                            .setFullScreenIntent(pi, true)
                            .setOngoing(true)
                            .setAutoCancel(true)
                            .setTimeoutAfter(90000)
                            .build());
        } catch (Exception ignored) { }
    }

    private void cancelIncomingNotification() {
        try {
            NotificationManager nm = getSystemService(NotificationManager.class);
            if (nm != null) nm.cancel(CALL_NOTIFICATION_ID);
        } catch (Exception ignored) { }
    }

    /** 来电轮询（msgPollRunnable 每轮顺带调用；前台 3 秒/后台 30 秒）。 */
    protected void pollCallInbox() {
        String base = serverBase();
        if (base.isEmpty() || !isKnownServerBase(base) || pollingInbox || destroyed) return;
        if (callDialog != null && callDialog.isShowing()) return;
        pollingInbox = true;
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/api/calls/inbox?name="
                        + java.net.URLEncoder.encode(mySenderName(), "UTF-8")));
                JSONArray arr = o.optJSONArray("calls");
                handler.post(() -> {
                    pollingInbox = false;
                    if (arr == null) return;
                    for (int i = 0; i < arr.length(); i++) {
                        JSONObject c = arr.optJSONObject(i);
                        if (c == null) continue;
                        String id = c.optString("id");
                        if (id.isEmpty() || seenIncoming.contains(id)) continue;
                        if (seenIncoming.size() > 200) seenIncoming.clear();
                        seenIncoming.add(id);
                        showIncoming(c);
                        break;
                    }
                });
            } catch (Exception ignored) {
                pollingInbox = false; // 旧版小主机无此接口时静默，不打扰聊天
            }
        });
    }

    private void showIncoming(final JSONObject c) {
        if (callDialog != null && callDialog.isShowing()) return;
        final String id = c.optString("id");
        final boolean video = c.optBoolean("video");
        final String caller = c.optString("caller", "家人");
        JSONArray inv = c.optJSONArray("invitees");
        final List<String> others = new ArrayList<>();
        if (inv != null) {
            for (int i = 0; i < inv.length(); i++) {
                String n = inv.optString(i);
                if (!n.isEmpty() && !n.equals(mySenderName())) others.add(n);
            }
        }
        if (incomingDialog != null) {
            try { incomingDialog.dismiss(); } catch (Exception ignored) { }
            incomingDialog = null;
        }
        incomingId = id;
        notifyIncoming(caller, video, id);
        incomingDialog = new AlertDialog.Builder(this)
                .setTitle(caller + " 邀请你" + (video ? "视频" : "语音") + "通话")
                .setMessage(others.isEmpty() ? "点「接听」开始通话"
                        : "还有 " + String.join("、", others) + " 也被邀请")
                .setPositiveButton("接听", (d, w) -> {
                    incomingDialog = null;
                    cancelIncomingNotification();
                    ensureCallPerms(video, () -> joinCall(id, video, others));
                })
                .setNegativeButton("拒绝", (d, w) -> {
                    incomingDialog = null;
                    cancelIncomingNotification();
                    ioExecute(() -> {
                        try { callPost("/api/calls/" + id + "/decline", null); }
                        catch (Exception ignored) { }
                    });
                })
                .setCancelable(false)
                .show();
        // 90 秒邀请过期自动关（服务端 inbox 同步过期）
        handler.postDelayed(() -> {
            if (incomingDialog != null && id.equals(incomingId)) {
                incomingDialog.dismiss();
                incomingDialog = null;
                cancelIncomingNotification();
            }
        }, 90000);
    }

    private void joinCall(final String id, final boolean video,
                          final List<String> others) {
        ioExecute(() -> {
            try {
                callPost("/api/calls/" + id + "/join", null);
                fetchIceThen(() -> openCallUi(id, video, others, false));
            } catch (Exception e) {
                handler.post(() -> showFailureHelp("接听", connErrorLabel(e),
                        () -> joinCall(id, video, others)));
            }
        });
    }

    // ---------- 通话界面（WebView WebRTC） ----------

    private void openCallUi(String id, boolean video, List<String> peers,
                            boolean outgoing) {
        if (destroyed) return;
        callId = id;
        callVideo = video;
        callOutgoing = outgoing;
        callStartedAt = System.currentTimeMillis();
        signalSince = 0;
        muted = false;
        camOff = false;
        speakerOn = video;
        callInvitees.clear();
        callInvitees.addAll(peers);

        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setBackgroundColor(Color.parseColor("#111827"));
        TextView title = text((peers.size() > 1 ? "多人" : "")
                + (video ? "视频通话" : "语音通话")
                + (peers.isEmpty() ? "" : " · " + String.join("、", peers)),
                20, Color.WHITE, true);
        title.setGravity(Gravity.CENTER);
        title.setPadding(dp(16), dp(18), dp(16), dp(4));
        col.addView(title);
        callStatusView = text((outgoing ? "正在呼叫，等对方接听…"
                : "正在接通…")
                + (turnHint.isEmpty() ? "" : "\n" + turnHint),
                15, Color.parseColor("#D1D5DB"), false);
        callStatusView.setGravity(Gravity.CENTER);
        callStatusView.setPadding(dp(16), 0, dp(16), dp(8));
        col.addView(callStatusView);

        callWeb = new WebView(this);
        callWeb.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        callWeb.setBackgroundColor(Color.parseColor("#111827"));
        callWeb.getSettings().setJavaScriptEnabled(true);
        callWeb.getSettings().setMediaPlaybackRequiresUserGesture(false);
        callWeb.getSettings().setDomStorageEnabled(true);
        callConnected = false;
        callWebReady = false;
        pendingJs.clear();
        callWeb.addJavascriptInterface(new CallBridge(), "Android");
        callWeb.setWebViewClient(new WebViewClient() {
            @Override public void onPageFinished(WebView view, String url) {
                callWebReady = true;
                for (String code : new java.util.ArrayList<>(pendingJs)) {
                    view.evaluateJavascript(code, null);
                }
                pendingJs.clear();
            }
        });
        callWeb.setWebChromeClient(new WebChromeClient() {
            @Override
            public void onPermissionRequest(final PermissionRequest req) {
                // App 层权限已申请通过才打开界面，这里只放行麦克风/（视频通话时的）摄像头
                handler.post(() -> {
                    List<String> allow = new ArrayList<>();
                    for (String res : req.getResources()) {
                        if (PermissionRequest.RESOURCE_AUDIO_CAPTURE.equals(res)
                                || (video && PermissionRequest.RESOURCE_VIDEO_CAPTURE.equals(res))) {
                            allow.add(res);
                        }
                    }
                    if (allow.isEmpty()) req.deny();
                    else req.grant(allow.toArray(new String[0]));
                });
            }
        });
        col.addView(callWeb);

        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER);
        row.setPadding(dp(8), dp(12), dp(8), dp(16));
        final Button muteBtn = callCtlBtn("静音");
        muteBtn.setOnClickListener(v -> {
            muted = !muted;
            muteBtn.setText(muted ? "取消静音" : "静音");
            js("window.__setMuted(" + muted + ")");
        });
        row.addView(muteBtn);
        final Button speakerBtn = callCtlBtn(speakerOn ? "听筒" : "扬声器");
        speakerBtn.setOnClickListener(v -> {
            speakerOn = !speakerOn;
            speakerBtn.setText(speakerOn ? "听筒" : "扬声器");
            applyAudioRoute();
        });
        row.addView(speakerBtn);
        if (video) {
            final Button camBtn = callCtlBtn("关摄像头");
            camBtn.setOnClickListener(v -> {
                camOff = !camOff;
                camBtn.setText(camOff ? "开摄像头" : "关摄像头");
                js("window.__setCam(" + !camOff + ")");
            });
            row.addView(camBtn);
        }
        Button hangBtn = button("挂断", Color.parseColor("#DC2626"), Color.WHITE);
        LinearLayout.LayoutParams hlp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, dp(52));
        hlp.leftMargin = dp(6);
        hangBtn.setLayoutParams(hlp);
        hangBtn.setPadding(dp(24), 0, dp(24), 0);
        hangBtn.setOnClickListener(v -> endCall(true));
        row.addView(hangBtn);
        col.addView(row);

        callDialog = new AlertDialog.Builder(this).setView(col)
                .setCancelable(false).create();
        callDialog.show();
        if (callDialog.getWindow() != null) {
            callDialog.getWindow().setLayout(
                    LinearLayout.LayoutParams.MATCH_PARENT,
                    LinearLayout.LayoutParams.MATCH_PARENT);
        }
        applyAudioRoute();
        callWeb.loadDataWithBaseURL("https://call.family-nas.local/",
                callHtml(video, mySenderName()), "text/html", "utf-8", null);
        pollSignals();
        // 呼叫 45 秒无人接听自动结束，不无限响铃
        handler.postDelayed(() -> {
            if (outgoing && id.equals(callId)
                    && callDialog != null && callDialog.isShowing()
                    && !callConnected) {
                endCall(true);
                Toast.makeText(this, "对方未接听", Toast.LENGTH_LONG).show();
            }
        }, 45000);
    }

    private boolean callConnected;

    private Button callCtlBtn(String label) {
        Button b = new Button(this);
        b.setText(label);
        b.setTextSize(15);
        b.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);
        b.setTextColor(Color.WHITE);
        b.setBackground(roundBg(Color.parseColor("#374151"), 24));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, dp(52));
        lp.leftMargin = dp(6); lp.rightMargin = dp(6);
        b.setLayoutParams(lp);
        b.setPadding(dp(16), 0, dp(16), 0);
        return b;
    }

    private void applyAudioRoute() {
        try {
            AudioManager am = getSystemService(AudioManager.class);
            if (am == null) return;
            am.setMode(AudioManager.MODE_IN_COMMUNICATION);
            am.setSpeakerphoneOn(speakerOn);
        } catch (Exception ignored) { }
    }

    private void js(String code) {
        if (callWeb == null) return;
        if (!callWebReady) { pendingJs.add(code); return; }
        callWeb.evaluateJavascript(code, null);
    }

    /** JS 桥：页面发信令/报状态。信令经 Java 带令牌 POST，页面不接触令牌。 */
    private class CallBridge {
        @JavascriptInterface
        public void sendSignal(final String to, final String type,
                               final String data) {
            final String id = callId;
            if (id.isEmpty()) return;
            ioExecute(() -> {
                try {
                    JSONObject b = new JSONObject();
                    b.put("to", to);
                    b.put("type", type);
                    b.put("data", data);
                    callPost("/api/calls/" + id + "/signal", b);
                } catch (Exception ignored) { }
            });
        }

        @JavascriptInterface
        public void onEvent(final String type, final String msg) {
            handler.post(() -> {
                if (callStatusView == null) return;
                if ("connected".equals(type)) {
                    callConnected = true;
                    callStatusView.setText("通话中");
                } else if ("error".equals(type)) {
                    callStatusView.setText("通话出问题：" + msg);
                } else if ("peer-left".equals(type)) {
                    callStatusView.setText(msg + " 已离开");
                }
            });
        }
    }

    private void pollSignals() {
        final String id = callId;
        if (id.isEmpty() || destroyed) return;
        if (callDialog == null || !callDialog.isShowing()) return;
        if (!pollingSignals) {
            pollingSignals = true;
            ioExecute(() -> {
                try {
                    JSONObject o = new JSONObject(httpGet(serverBase()
                            + "/api/calls/" + id + "/signals?since="
                            + signalSince + "&name="
                            + java.net.URLEncoder.encode(mySenderName(), "UTF-8")));
                    JSONArray sigs = o.optJSONArray("signals");
                    JSONArray parts = o.optJSONArray("participants");
                    boolean ended = o.optBoolean("ended");
                    handler.post(() -> {
                        pollingSignals = false;
                        if (!id.equals(callId)) return;
                        if (parts != null) {
                            js("window.__participants("
                                    + JSONObject.quote(parts.toString()) + ")");
                            if (parts.length() > 1 && !callConnected
                                    && callStatusView != null) {
                                callStatusView.setText("对方已接听，正在接通…");
                            }
                        }
                        if (sigs != null) {
                            for (int i = 0; i < sigs.length(); i++) {
                                JSONObject s = sigs.optJSONObject(i);
                                if (s == null) continue;
                                signalSince = Math.max(signalSince,
                                        s.optLong("id"));
                                js("window.__signal("
                                        + JSONObject.quote(s.optString("from"))
                                        + "," + JSONObject.quote(s.optString("type"))
                                        + "," + JSONObject.quote(s.optString("data"))
                                        + ")");
                            }
                        }
                        if (ended) {
                            endCall(false);
                            Toast.makeText(CallModule.this, "通话已结束",
                                    Toast.LENGTH_SHORT).show();
                        }
                    });
                } catch (Exception e) {
                    pollingSignals = false;
                }
            });
        }
        handler.postDelayed(this::pollSignals, 1000);
    }

    protected void endCall(boolean notifyServer) {
        final String id = callId;
        callId = "";
        callConnected = false;
        if (notifyServer && !id.isEmpty()) {
            ioExecute(() -> {
                try { callPost("/api/calls/" + id + "/leave", null); }
                catch (Exception ignored) { }
            });
        }
        js("window.__hangup && window.__hangup()");
        if (callWeb != null) {
            callWeb.destroy();
            callWeb = null;
            callWebReady = false;
            pendingJs.clear();
        }
        if (incomingDialog != null) {
            try { incomingDialog.dismiss(); } catch (Exception ignored) { }
            incomingDialog = null;
            incomingId = "";
            cancelIncomingNotification();
        }
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        callStatusView = null;
        try {
            AudioManager am = getSystemService(AudioManager.class);
            if (am != null) {
                am.setSpeakerphoneOn(false);
                am.setMode(AudioManager.MODE_NORMAL);
            }
        } catch (Exception ignored) { }
        if (!callInvitees.isEmpty()) {
            long sec = Math.max(0,
                    (System.currentTimeMillis() - callStartedAt) / 1000);
            addSystemMsg((callVideo ? "视频" : "语音") + "通话结束（"
                    + String.join("、", callInvitees) + "，约 " + sec + " 秒）");
            callInvitees.clear();
        }
    }

    /** WebRTC 页面：mesh，每位参与者一条 PeerConnection；名字小的一方发 offer 防 glare。 */
    private String callHtml(boolean video, String me) {
        String meJson = JSONObject.quote(me);
        return "<!doctype html><html><head><meta charset=utf-8>"
            + "<meta name=viewport content='width=device-width,initial-scale=1'>"
            + "<style>body{margin:0;background:#111827;color:#fff;"
            + "font-family:sans-serif}#grid{display:flex;flex-wrap:wrap;gap:8px;"
            + "padding:8px}.tile{flex:1 1 42%;background:#1f2937;border-radius:16px;"
            + "overflow:hidden;min-height:160px;position:relative}"
            + "video{width:100%;height:100%;object-fit:cover;display:block;"
            + "background:#1f2937}.name{position:absolute;left:10px;bottom:8px;"
            + "font-size:14px;text-shadow:0 1px 3px #000}"
            + ".audio{display:flex;align-items:center;justify-content:center;"
            + "height:160px;font-size:44px}</style></head><body>"
            + "<div id=grid></div><script>"
            + "var ME=" + meJson + ",VIDEO=" + video
            + ",ICE=" + iceServersJson + ";"
            + "var pcs={},pendingIce={},localStream=null,localReady=null,joined=[],leftPeers={};"
            + "function tileId(name){var h='';for(var i=0;i<name.length;i++){"
            + "h+=name.charCodeAt(i).toString(16)+'_';}return 't-'+h;}"
            + "function tile(name,stream,isLocal){"
            + "var id=tileId(name);"
            + "var el=document.getElementById(id);"
            + "if(!el){el=document.createElement('div');el.className='tile';el.id=id;"
            + "document.getElementById('grid').appendChild(el);}"
            + "el.innerHTML='';"
            + "if(VIDEO){var v=document.createElement('video');"
            + "v.autoplay=true;v.playsInline=true;v.srcObject=stream;"
            + "if(isLocal)v.muted=true;el.appendChild(v);}"
            + "else{var a=document.createElement('div');a.className='audio';"
            + "a.textContent='👤';el.appendChild(a);"
            + "if(!isLocal){var au=document.createElement('audio');au.autoplay=true;"
            + "au.srcObject=stream;el.appendChild(au);}}"
            + "var n=document.createElement('div');n.className='name';"
            + "n.textContent=name+(isLocal?'（我）':'');el.appendChild(n);}"
            + "function pcFor(peer){if(pcs[peer])return pcs[peer];"
            + "var pc=new RTCPeerConnection({iceServers:ICE});pcs[peer]=pc;"
            + "if(localStream)localStream.getTracks().forEach(function(t){"
            + "pc.addTrack(t,localStream);});"
            + "pc.onicecandidate=function(e){if(e.candidate)"
            + "Android.sendSignal(peer,'ice',JSON.stringify(e.candidate));};"
            + "pc.ontrack=function(e){var s=(e.streams&&e.streams[0])||new MediaStream([e.track]);"
            + "tile(peer,s,false);"
            + "Android.onEvent('connected',peer);};"
            + "pc.onconnectionstatechange=function(){"
            + "if(pc.connectionState==='connected')"
            + "Android.onEvent('connected',peer);"
            + "if(pc.connectionState==='failed')"
            + "Android.onEvent('error','和'+peer+'连接失败，检查网络后重试');};"
            + "return pc;}"
            + "async function offerTo(peer){var pc=pcFor(peer);"
            + "var o=await pc.createOffer();await pc.setLocalDescription(o);"
            + "Android.sendSignal(peer,'offer',JSON.stringify(o));}"
            + "window.__participants=function(json){var list=JSON.parse(json);"
            + "list.forEach(function(name){delete leftPeers[name];"
            + "if(name===ME||joined.indexOf(name)>=0)"
            + "return;joined.push(name);"
            + "if(localStream&&ME<name)offerTo(name);});"
            + "joined=joined.filter(function(name){"
            + "if(list.indexOf(name)>=0)return true;"
            + "leftPeers[name]=true;"
            + "if(pcs[name]){pcs[name].close();delete pcs[name];}"
            + "var el=document.getElementById(tileId(name));"
            + "if(el)el.remove();Android.onEvent('peer-left',name);return false;});};"
            + "window.__signal=async function(from,type,data){try{"
            + "if(type==='offer'){if(localReady)await localReady;"
            + "if(leftPeers[from])return;"
            + "var pc=pcFor(from);"
            + "await pc.setRemoteDescription(JSON.parse(data));"
            + "flushIce(from);var a=await pc.createAnswer();"
            + "await pc.setLocalDescription(a);"
            + "Android.sendSignal(from,'answer',JSON.stringify(a));}"
            + "else if(type==='answer'){var pc2=pcs[from];if(!pc2)return;"
            + "await pc2.setRemoteDescription(JSON.parse(data));flushIce(from);}"
            + "else if(type==='ice'){var c=JSON.parse(data);"
            + "var pc3=pcs[from];"
            + "if(pc3&&pc3.remoteDescription)await pc3.addIceCandidate(c);"
            + "else{(pendingIce[from]=pendingIce[from]||[]).push(c);}}"
            + "}catch(e){Android.onEvent('error',String(e));}};"
            + "function flushIce(peer){var q=pendingIce[peer]||[];"
            + "pendingIce[peer]=[];q.forEach(function(c){"
            + "pcs[peer].addIceCandidate(c).catch(function(){});});}"
            + "window.__setMuted=function(m){if(localStream)"
            + "localStream.getAudioTracks().forEach(function(t){t.enabled=!m;});};"
            + "window.__setCam=function(on){if(localStream)"
            + "localStream.getVideoTracks().forEach(function(t){t.enabled=on;});};"
            + "window.__hangup=function(){Object.keys(pcs).forEach(function(k){"
            + "pcs[k].close();});if(localStream)localStream.getTracks()"
            + ".forEach(function(t){t.stop();});};"
            + "localReady=(async function(){try{"
            + "localStream=await navigator.mediaDevices.getUserMedia({"
            + "audio:{echoCancellation:true,noiseSuppression:true},"
            + "video:VIDEO?{facingMode:'user'}:false});"
            + "tile(ME,localStream,true);"
            + "joined.forEach(function(name){if(ME<name)offerTo(name);});"
            + "}catch(e){Android.onEvent('error','打不开麦克风/摄像头：'+e);}})();"
            + "</script></body></html>";
    }
}
