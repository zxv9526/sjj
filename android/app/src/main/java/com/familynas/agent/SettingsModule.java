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
/** 模块：设置页与本机 agent 启停。 */
abstract class SettingsModule extends NetModule {
    protected ScrollView buildSettingsPage() {
        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setPadding(dp(24), dp(8), dp(24), dp(32));
        root.setBackgroundColor(cBg);
        root.addView(pageTitle("设置"));
        root.addView(sectionTitle("我的小主机"));
        TextView serverLabel = text("服务器地址（小主机聊天服务）：", 16,
                cText, false);
        serverLabel.setPadding(0, dp(28), 0, dp(8));
        root.addView(serverLabel);

        serverInput = new EditText(this);
        serverInput.setHint("如 http://192.168.1.10:8766");
        serverInput.setTextSize(16);
        serverInput.setSingleLine(true);
        serverInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        serverInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        serverInput.setText(serverBase());
        root.addView(serverInput);
        dualAddrView = text("", 13, cSub, false);
        dualAddrView.setPadding(dp(4), dp(8), dp(4), 0);
        root.addView(dualAddrView);
        updateDualAddrView();

        discoverBtn = button("自动查找小主机", cCard, GREEN);
        discoverBtn.setOnClickListener(v -> discoverHosts());
        root.addView(discoverBtn);

        Button saveBtn = button("保存服务器地址", GREEN, Color.WHITE);
        saveBtn.setOnClickListener(v -> saveServer());
        root.addView(saveBtn);

        root.addView(sectionTitle("家庭成员"));
        TextView joinLabel = text("你的名字 + 小主机配对令牌：", 16,
                cText, false);
        joinLabel.setPadding(0, dp(28), 0, dp(8));
        root.addView(joinLabel);
        nameInput = new EditText(this);
        nameInput.setHint("你的名字，如：爸爸");
        nameInput.setTextSize(16); nameInput.setSingleLine(true);
        nameInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        nameInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        nameInput.setText(pref(KEY_NAME));
        root.addView(nameInput);
        tokenInput = new EditText(this);
        tokenInput.setHint("配对令牌（已保存则留空不变）");
        tokenInput.setInputType(0x00000081); // textPassword，不回显已保存令牌
        tokenInput.setTextSize(16); tokenInput.setSingleLine(true);
        tokenInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        tokenInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        root.addView(tokenInput);
        Button joinBtn = button("加入家庭", GREEN, Color.WHITE);
        // 地址先校验/确认保存成功，再加入；校验不过或等确认时不拿旧地址去加入
        joinBtn.setOnClickListener(v -> saveServer(this::joinFamily));
        root.addView(joinBtn);
        TextView addrTip = text("点“自动查找小主机”可自动填入地址（手机要和小主机连同一 WiFi）；"
                + "也可手动填小主机局域网地址，如 http://小主机局域网IP:8766，"
                + "同机 Termux 后端填 http://127.0.0.1:8766；组网对端填 http://100.x.x.x:8765（组网成功后会自动填）。聊天服务由小主机 agent 自带，不用另装。",
                14, cSub, false);
        addrTip.setPadding(0, dp(12), 0, 0);
        root.addView(addrTip);


        // 显示与易用：大字简洁开关（大字号+大按钮，持久化，默认开）
        root.addView(sectionTitle("显示与易用"));
        LinearLayout elderRow = new LinearLayout(this);
        elderRow.setOrientation(LinearLayout.HORIZONTAL);
        elderRow.setGravity(Gravity.CENTER_VERTICAL);
        elderRow.setBackground(roundBg(cCard, RADIUS_CARD));
        elderRow.setPadding(dp(18), dp(14), dp(18), dp(14));
        elderRow.setLayoutParams(matchWrap(12));
        LinearLayout elderCol = new LinearLayout(this);
        elderCol.setOrientation(LinearLayout.VERTICAL);
        elderCol.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        elderCol.addView(text("大字简洁", SP_HEAD, cText, true));
        elderCol.addView(text("字更大、按钮更大，看得清点得准", SP_SUB, cSub, false));
        elderRow.addView(elderCol);
        android.widget.Switch elderSwitch = new android.widget.Switch(this);
        elderSwitch.setChecked(elderMode);
        elderSwitch.setMinHeight(dp(touchDp(TOUCH_MIN)));
        elderSwitch.setOnCheckedChangeListener((btn, checked) -> {
            if (checked == elderMode) return;
            getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                    .putBoolean(KEY_ELDER, checked).apply();
            // 手动切换也算已选过，首启二选一不再弹
            getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                    .putBoolean(KEY_DISPLAY_CHOSEN, true).apply();
            Toast.makeText(this, checked ? "已开启大字简洁" : "已关闭大字简洁",
                    Toast.LENGTH_SHORT).show();
            recreate(); // 重建界面让字号/按钮尺寸全局生效（恢复原页面）
        });
        elderRow.addView(elderSwitch);
        // 整行可点切换，不必精确点开关本身
        elderRow.setOnClickListener(v -> elderSwitch.setChecked(!elderMode));
        root.addView(elderRow);

        // 高级：组网自配等敏感项默认折叠，点标题展开
        TextView advancedTitle = sectionTitle("高级（组网自配）›");
        advancedTitle.setMinHeight(dp(touchDp(TOUCH_MIN)));
        advancedTitle.setGravity(Gravity.CENTER_VERTICAL);
        root.addView(advancedTitle);
        LinearLayout advancedBox = new LinearLayout(this);
        advancedBox.setOrientation(LinearLayout.VERTICAL);
        advancedBox.setVisibility(View.GONE);
        advancedTitle.setOnClickListener(v -> {
            boolean show = advancedBox.getVisibility() != View.VISIBLE;
            advancedBox.setVisibility(show ? View.VISIBLE : View.GONE);
            advancedTitle.setText(show ? "高级（组网自配）⌄" : "高级（组网自配）›");
        });
        TextView adminTip = text("组网由你自己注册配置，我们不提供 Tailscale 账号："
                + "到 tailscale.com 注册，在后台 Settings → Keys 生成机密（auth key），填到下面；"
                + "也可以粘贴 HC2: 开头的授权码（码里带机密，粘贴后下方会显示识别结果）。"
                + "可保存到本机（手机自己组网），也可下发到上方家庭服务器地址的小主机（小主机组网）；"
                + "HC2 多为一次性码，只能用在一台设备，两处二选一。"
                + "机密不会明文显示，也不会保存在手机里。控制面留空用官方，自建 Headscale 才填。",
                14, cSub, false);
        adminTip.setPadding(0, dp(8), 0, dp(8));
        advancedBox.addView(adminTip);
        authKeyInput = new EditText(this);
        authKeyInput.setHint("粘贴 Tailscale 机密 tskey-auth-... 或 HC2: 授权码");
        // textPassword | textMultiLine：长授权码粘贴后可换行，不截断
        authKeyInput.setInputType(0x00020081);
        authKeyInput.setTextSize(16); authKeyInput.setSingleLine(false);
        authKeyInput.setMinLines(2);
        authKeyInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        authKeyInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        advancedBox.addView(authKeyInput);
        authInfoView = text("", 14, cSub, false);
        authInfoView.setPadding(0, dp(8), 0, 0);
        advancedBox.addView(authInfoView);
        authKeyInput.addTextChangedListener(new android.text.TextWatcher() {
            @Override public void beforeTextChanged(CharSequence s, int a, int b, int c) {}
            @Override public void onTextChanged(CharSequence s, int a, int b, int c) {}
            @Override public void afterTextChanged(android.text.Editable s) {
                updateAuthInputInfo();
            }
        });
        controlInput = new EditText(this);
        controlInput.setHint("控制面地址（可留空）https://...");
        controlInput.setTextSize(16); controlInput.setSingleLine(true);
        controlInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        controlInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        controlInput.setText(pref("ts_control_url"));
        advancedBox.addView(controlInput);
        ownerTokenInput = new EditText(this);
        ownerTokenInput.setHint("机主令牌（已配置过改配置时用）");
        ownerTokenInput.setInputType(0x00000081); // textPassword
        ownerTokenInput.setTextSize(16); ownerTokenInput.setSingleLine(true);
        ownerTokenInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        ownerTokenInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        LinearLayout.LayoutParams ownerLp = matchWrap(12);
        ownerTokenInput.setLayoutParams(ownerLp);
        advancedBox.addView(ownerTokenInput);
        setupCodeInput = new EditText(this);
        setupCodeInput.setHint("首次配置码（小主机界面上的8位数字，首次下发必填）");
        setupCodeInput.setInputType(2); // number
        setupCodeInput.setTextSize(16); setupCodeInput.setSingleLine(true);
        setupCodeInput.setBackground(roundBg(cInput, RADIUS_INPUT));
        setupCodeInput.setPadding(dp(14), dp(12), dp(14), dp(12));
        setupCodeInput.setLayoutParams(matchWrap(12));
        advancedBox.addView(setupCodeInput);
        TextView ownerTip = text("机主令牌只在小主机已配置过、要改配置时才需要；"
                + "小主机首次配置需填小主机界面上的8位首次配置码（开机 2 小时内、同一局域网）。",
                14, cSub, false);
        ownerTip.setPadding(0, dp(8), 0, 0);
        advancedBox.addView(ownerTip);
        Button adminSaveBtn = button("保存组网配置到本机", cCard, GREEN);
        adminSaveBtn.setOnClickListener(v -> saveAdminConfig());
        advancedBox.addView(adminSaveBtn);
        pushAdminBtn = button("下发组网配置到小主机", GREEN, Color.WHITE);
        pushAdminBtn.setOnClickListener(v -> pushAdminConfigToHost());
        advancedBox.addView(pushAdminBtn);
        statusView = text("本机组网服务未启动", 16, cSub, true);
        statusView.setGravity(Gravity.CENTER);
        statusView.setPadding(dp(16), dp(14), dp(16), dp(14));
        statusView.setBackground(roundBg(cCard, RADIUS_BTN));
        statusView.setLayoutParams(matchWrap(12));
        advancedBox.addView(statusView);
        startStopBtn = button("启动本机组网服务", GREEN, Color.WHITE);
        startStopBtn.setOnClickListener(v -> toggleAgent());
        advancedBox.addView(startStopBtn);


        root.addView(advancedBox);

        root.addView(sectionTitle("使用说明"));
        TextView tip = text(
                "\n使用说明：\n"
                        + "1. 管理员在“高级”里粘贴自己 Tailscale 机密或 HC2: 授权码：手机组网点“保存到本机”，小主机组网点“下发到小主机”（HC2 一次性码二选一）\n"
                        + "2. 自动查找或填好家庭服务器地址后，到“聊天”页和家人聊天\n"
                        + "3. 请保持本应用运行，不要划掉后台",
                15, cSub, false);
        root.addView(tip);

        ScrollView scroll = new ScrollView(this);
        scroll.addView(root);
        return scroll;
    }


    /** 输入框内容变化时显示识别摘要（HC2 家庭/有效期或 tskey），不显示机密原文。 */
    protected void updateAuthInputInfo() {
        if (authInfoView == null || authKeyInput == null) return;
        String s = authKeyInput.getText().toString().trim();
        if (s.isEmpty()) {
            authInfoView.setText("");
            return;
        }
        Hc2.Result r = Hc2.parse(s,
                controlInput == null ? "" : controlInput.getText().toString());
        authInfoView.setText(r.ok() ? r.parsed.summary() : r.error);
        authInfoView.setTextColor(r.ok()
                ? Color.parseColor("#1A7F37") : cDanger);
    }

    /** 管理员保存组网配置到本机：解析 tskey/HC2 后下发给本地 agent（127.0.0.1:18090）。 */
    protected void saveAdminConfig() {
        if (authKeyInput == null || controlInput == null) return;
        String raw = authKeyInput.getText().toString().trim();
        String control = controlInput.getText().toString().trim();
        if (!control.isEmpty() && !control.startsWith("https://")) {
            Toast.makeText(this, "控制面地址应为 https:// 开头或留空", Toast.LENGTH_LONG).show();
            return;
        }
        // 输入框留空 = 只改控制面、保留已存机密（旧行为）；填了就必须能解析
        Hc2.Parsed parsed = null;
        if (!raw.isEmpty()) {
            Hc2.Result r = Hc2.parse(raw, control);
            if (!r.ok()) {
                Toast.makeText(this, r.error, Toast.LENGTH_LONG).show();
                updateAuthInputInfo();
                return;
            }
            parsed = r.parsed;
        }
        if (parsed != null && parsed.isHc2) {
            // 一次性码防误用：保存到本机就不能再拿同一个码下发小主机
            Hc2.Parsed p = parsed;
            new AlertDialog.Builder(this).setTitle("把 HC2 授权码用在本机？")
                    .setMessage(p.summary()
                            + "\n\n确认后授权码将用于这台手机组网，不能再下发到小主机。")
                    .setNegativeButton("取消", null)
                    .setPositiveButton("确认保存到本机",
                            (d, w) -> doSaveAdminConfig(p, control)).show();
            return;
        }
        doSaveAdminConfig(parsed, control);
    }

    protected void doSaveAdminConfig(Hc2.Parsed parsed, String manualControl) {
        String key = parsed == null ? "" : parsed.authKey;
        String control = parsed == null ? manualControl : parsed.controlUrl;
        if (!AgentService.isRunning()) {
            if (!agentBinaryExists()) {
                Toast.makeText(this, "缺少 agent 组件，请安装完整版 APK",
                        Toast.LENGTH_LONG).show();
                return;
            }
            toggleAgent(); // 自动启动，下面重试循环等它就绪后自动保存，不用再点一次
            Toast.makeText(this, "正在启动本机组网服务并自动保存…",
                    Toast.LENGTH_LONG).show();
        }
        // HC2 码里带的控制面回填到输入框，让用户看得见实际用的控制面
        if (!control.isEmpty() && controlInput.getText().toString().trim().isEmpty()) {
            controlInput.setText(control);
        }
        getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                .putString("ts_control_url", control).apply();
        ioExecute(() -> {
            String msg;
            try {
                JSONObject body = new JSONObject()
                        .put("auth_key", key).put("control_url", control);
                JSONObject r = null;
                Exception lastErr = null;
                for (int i = 0; i < 20 && r == null; i++) {
                    try {
                        r = postLocal("/admin/config", body);
                    } catch (Exception e) {
                        lastErr = e; // agent 刚启动 UI 端口未就绪，等 1 秒重试
                        // agent 已明确启动失败/退出就提前结束，别干等 20 秒
                        if (i >= 2 && !AgentService.isRunning()
                                && !AgentService.lastError().isEmpty()) {
                            break;
                        }
                        Thread.sleep(1000);
                    }
                }
                if (r == null) throw lastErr == null ? new Exception("no agent") : lastErr;
                msg = r.optBoolean("ok")
                        ? (r.optBoolean("restart_required")
                            ? "已保存，停止再启动后生效" : "已保存，正在连接…")
                        : "保存失败：" + r.optString("error", "");
                if (r.optBoolean("ok")) handler.post(() -> authKeyInput.setText(""));
            } catch (Exception e) {
                msg = "保存失败：本机组网服务无响应（" + AgentService.lastError() + "），输入内容已保留";
            }
            String m = msg;
            handler.post(() -> Toast.makeText(this, m, Toast.LENGTH_LONG).show());
        });
    }



    /** 本机 agent 本地 UI 令牌（agent 每进程随机生成写状态目录，0600）：
     *  本地 UI 已加鉴权，APK 请求必须带 X-UI-Token，否则 401。每次现读，
     *  agent 重启换令牌后自动跟上。 */
    protected String localUiToken() {
        try {
            java.io.File f = new java.io.File(
                    new java.io.File(getFilesDir(), "agent-state"), "ui-token");
            try (java.io.FileInputStream in = new java.io.FileInputStream(f)) {
                return new String(readAllBytesCompat(in), StandardCharsets.UTF_8).trim();
            }
        } catch (Exception e) {
            return "";
        }
    }

    protected JSONObject postLocal(String path, JSONObject body) throws Exception {
        HttpURLConnection c = (HttpURLConnection) new URL(
                "http://127.0.0.1:18090" + path).openConnection();
        try {
            c.setRequestMethod("POST");
            c.setConnectTimeout(3000); c.setReadTimeout(3000);
            c.setRequestProperty("Content-Type", "application/json");
            String uiTok = localUiToken();
            if (!uiTok.isEmpty()) c.setRequestProperty("X-UI-Token", uiTok);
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

    protected void saveServer() {
        saveServer(null);
    }

    /**
     * 手动保存服务器地址：
     * - 先做格式校验，非法不保存、不清令牌，输入原样保留让用户改；
     * - 清空已保存地址要二次确认（会清加入令牌与聊天记录），
     *   取消则恢复输入框为原地址；
     * - 换到另一台小主机（非已保存双地址）也要确认，防打错地址
     *   一保存就把令牌/聊天清掉；
     * - 保存成功后才执行 afterSave（如加入家庭），等确认/校验失败不执行。
     */
    protected void saveServer(Runnable afterSave) {
        if (serverInput == null) return;
        String prev = serverBase();
        String raw = serverInput.getText().toString();
        String s = normalizeServerUrl(raw);
        if (s.isEmpty()) {
            if (prev.isEmpty()) {
                Toast.makeText(this, "请先填写服务器地址，或点“自动查找小主机”",
                        Toast.LENGTH_LONG).show();
                return;
            }
            new AlertDialog.Builder(this)
                    .setTitle("清空服务器地址？")
                    .setMessage("清空后将断开与小主机（" + prev + "）的连接，"
                            + "已加入家庭的令牌和本机聊天记录会被清除，"
                            + "之后要重新填写地址并重新加入家庭。")
                    .setNegativeButton("取消", (d, w) -> serverInput.setText(prev))
                    .setPositiveButton("确认清空", (d, w) -> {
                        serverInput.setText("");
                        doSaveServer("");
                    })
                    .show();
            return;
        }
        String err = validateServerAddr(s);
        if (!err.isEmpty()) {
            Toast.makeText(this, "地址没保存：" + err
                    + "。原地址和加入状态未改变", Toast.LENGTH_LONG).show();
            return;
        }
        serverInput.setText(s);
        boolean switchMachine = !prev.isEmpty() && !s.equals(prev)
                && !isKnownServerBase(s);
        if (switchMachine) {
            new AlertDialog.Builder(this)
                    .setTitle("换一台小主机？")
                    .setMessage("新地址 " + s + " 与当前小主机（" + prev
                            + "）不同。保存后旧小主机的加入令牌和本机聊天记录"
                            + "会被清除，需要重新加入家庭。\n"
                            + "如果只是同一台小主机的另一个地址（局域网/组网），"
                            + "请先用“自动查找小主机”验证，验证通过会自动保存双地址不清令牌。")
                    .setNegativeButton("取消", (d, w) -> serverInput.setText(prev))
                    .setPositiveButton("确认保存", (d, w) -> {
                        serverInput.setText(s);
                        doSaveServer(s);
                        if (afterSave != null) afterSave.run();
                    })
                    .show();
            return;
        }
        doSaveServer(s);
        if (afterSave != null) afterSave.run();
    }

    private void doSaveServer(String s) {
        autoPickTriedAddr = ""; autoPickTriedAddrs.clear(); // 地址手动变更后允许重新自动识别组网对端
        boolean clearedTokens = saveServerAddress(s);
        Toast.makeText(this, s.isEmpty()
                ? "已清空服务器地址"
                : clearedTokens
                        ? "已保存，服务器已更换，请重新加入家庭" : "已保存",
                clearedTokens || s.isEmpty()
                        ? Toast.LENGTH_LONG : Toast.LENGTH_SHORT).show();
        checkChatConnection();
    }

    // ---------- 局域网发现小主机 ----------

    /** minSdk 26 兼容读取（InputStream.readAllBytes 需 API 33），限 4MB 防爆内存。 */
    protected boolean agentBinaryExists() {
        return new File(getApplicationInfo().nativeLibraryDir,
                "libnasagent.so").exists();
    }

    protected void toggleAgent() {
        if (statusView == null) return;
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

    protected void refreshButtons() {
        updateDualAddrView();
        if (startStopBtn == null || statusView == null) return;
        boolean running = AgentService.isRunning();
        startStopBtn.setText(running ? "停止本机组网服务" : "启动本机组网服务");
        startStopBtn.setBackground(roundBg(
                running ? cDanger : GREEN, 10));
        if (!running && startRequestedAt == 0) {
            // 进程不在了就别让状态行停留在之前的“已连接/运行中”
            String err = AgentService.lastError();
            if (!agentBinaryExists()) {
                String[] abis = Build.SUPPORTED_ABIS;
                statusView.setText("缺少本机架构（"
                        + (abis != null && abis.length > 0 ? abis[0] : "unknown")
                        + "）的 agent 组件，请安装完整版 APK");
            } else if (!err.isEmpty()) {
                statusView.setText(err);
            }
        }
    }

    // /uistatus 连续失败次数与防重叠标记（状态轮询用）
    protected int statusFailCount;
    protected volatile boolean statusFetching;

    protected final Runnable poll = new Runnable() {
        @Override
        public void run() {
            if (!polling) return;
            if (!statusFetching) {
                statusFetching = true;
                ioExecute(SettingsModule.this::fetchStatus);
            }
            handler.postDelayed(this, 2000);
        }
    };

    protected void fetchStatus() {
        HttpURLConnection c = null;
        try {
            c = (HttpURLConnection) new URL(
                    "http://127.0.0.1:18090/uistatus").openConnection();
            c.setConnectTimeout(1500);
            c.setReadTimeout(1500);
            String uiTok = localUiToken();
            if (!uiTok.isEmpty()) c.setRequestProperty("X-UI-Token", uiTok);
            String body = new String(readAllBytesCompat(c.getInputStream()),
                    StandardCharsets.UTF_8);
            JSONObject o = new JSONObject(body);
            String status = o.optString("status", "");
            String hostname = o.optString("hostname", "");
            boolean failed = o.optBoolean("failed", false);
            boolean needActivation = o.optBoolean("need_activation", false);
            handler.post(() -> {
                statusReceived = true;
                statusFailCount = 0;
                if (statusView == null) return;
                if (needActivation) {
                    statusView.setText("未配置组网：请在设置“高级”里粘贴自己 Tailscale 机密或 HC2: 授权码");
                } else if (failed) {
                    // 显示 agent 的真实错误（如一次性码已被用/过期），不要只说检查网络
                    statusView.setText(status.isEmpty()
                            ? "连接失败，请检查网络后重试" : status);
                } else if (!status.isEmpty()) {
                    statusView.setText(status);
                } else if (!hostname.isEmpty()) {
                    statusView.setText("本机组网已连接");
                }
                if (!hostname.isEmpty()) agentHostname = hostname;
                refreshButtons();
                maybeAutoPickPeer(o);
            });
        } catch (Exception ignored) {
            // agent 未启动/已退出/端口未就绪：状态行与按钮必须跟真实进程状态走，
            // 不能停留在上一次的“已连接”
            handler.post(() -> {
                statusFailCount++;
                if (!AgentService.isRunning()) {
                    if (startRequestedAt != 0 && !statusReceived) {
                        checkStartTimeout();
                    } else {
                        startRequestedAt = 0;
                        statusReceived = false;
                        agentHostname = "";
                        if (statusView != null) {
                            String err = AgentService.lastError();
                            if (!err.isEmpty()) {
                                statusView.setText(err);
                            } else if (!statusView.getText().toString()
                                    .contains("已停止")) {
                                statusView.setText("本机组网服务未启动");
                            }
                        }
                        refreshButtons();
                    }
                } else if (statusFailCount >= 3 && statusView != null) {
                    // 进程在但状态接口连续读不到：如实提示，不假装已连接
                    statusView.setText("本机组网服务运行中，但状态暂时读不到…");
                    refreshButtons();
                }
            });
        } finally {
            statusFetching = false;
            if (c != null) c.disconnect();
        }
    }

    // 组网对端逐个验证进行中标记，防状态轮询（2 秒一轮）重叠启动多轮验证
    protected boolean autoPickRunning;

    /**
     * 组网成功后处理在线对端（小主机的组网地址）：
     * - 还没有家庭服务器地址：先经组网代理验证对端 /api/discover 的
     *   hostname 与对端名单一致，验证通过才保存为生效地址；
     *   验证失败不保存、不清令牌（与局域网发现同一原则）。
     * - 已有地址（多为局域网）：hostname 与已保存小主机一致时，把组网
     *   地址记为备用双地址（不切换、不清令牌），离家后自动回退；
     *   hostname 对不上/未知则不记，避免把令牌发给别的对端。
     */
    protected void maybeAutoPickPeer(JSONObject status) {
        if (serverInput == null || autoPickRunning) return;
        try {
            org.json.JSONArray list = status.optJSONObject("peers") == null ? null
                    : status.optJSONObject("peers").optJSONArray("list");
            if (list == null) return;
            // 收集全部在线对端候选，逐个验证：第一个验不过继续下一个，
            // 不卡在第一个对端上（名单里可能有别的设备/离线假在线）。
            java.util.List<String[]> candidates = new java.util.ArrayList<>();
            for (int i = 0; i < list.length(); i++) {
                JSONObject peer = list.optJSONObject(i);
                if (peer == null || !peer.optBoolean("online")) continue;
                org.json.JSONArray ips = peer.optJSONArray("ips");
                if (ips == null || ips.length() == 0) continue;
                String ip = "";
                for (int j = 0; j < ips.length(); j++) {
                    String v = ips.optString(j).trim();
                    if (v.contains(".")) { ip = v; break; } // 优先 IPv4 组网地址
                }
                if (ip.isEmpty()) continue;
                String addr = "http://" + ip + ":8765";
                if (addr.equals(serverBase()) || isKnownServerBase(addr)
                        || autoPickTriedAddrs.contains(addr)) continue;
                candidates.add(new String[]{addr,
                        peer.optString("hostname").trim()});
            }
            if (candidates.isEmpty()) return;
            autoPickRunning = true;
            verifyPeerCandidate(candidates, 0);
        } catch (Exception ignored) { }
    }

    /** 逐个验证候选对端：验签+hostname 对上才保存/记备用；失败继续下一个。 */
    protected void verifyPeerCandidate(java.util.List<String[]> candidates,
                                       int idx) {
        if (idx >= candidates.size()) {
            autoPickRunning = false;
            return;
        }
        String addr = candidates.get(idx)[0];
        String peerHost = candidates.get(idx)[1];
        autoPickTriedAddr = addr;
        ioExecute(() -> {
            String verifiedHost = "";
            String verifiedFp = "";
            String nonce = identityNonce();
            HttpURLConnection c = null;
            try {
                // 裸连验证（openConn 对组网地址走本机代理），不带令牌；
                // 带 nonce 验身份签名，不只看 hostname（防仿冒）。
                c = openConn(addr + "/api/discover?nonce=" + nonce);
                c.setConnectTimeout(4000);
                c.setReadTimeout(4000);
                if (c.getResponseCode() == 200) {
                    JSONObject o = new JSONObject(new String(
                            readAllBytesCompat(c.getInputStream()),
                            StandardCharsets.UTF_8));
                    if ("family-nas".equals(o.optString("service"))) {
                        verifiedHost = o.optString("hostname").trim();
                        verifiedFp = verifyIdentity(o, nonce);
                    }
                }
            } catch (Exception ignored) {
                // 验证失败：下面继续下一个对端，不保存任何东西
            } finally {
                if (c != null) c.disconnect();
            }
            String vh = verifiedHost;
            String vfp = verifiedFp;
            handler.post(() -> {
                if (vh.isEmpty() || vfp.isEmpty()
                        || (!peerHost.isEmpty() && !peerHost.equals(vh))) {
                    // 这个对端验不过：不保存、不清令牌，继续验证下一个；
                    // 不记入已试集合，下一轮状态轮询还会重试它
                    autoPickTriedAddr = "";
                    verifyPeerCandidate(candidates, idx + 1);
                    return;
                }
                if (serverBase().isEmpty()) {
                    serverInput.setText(addr);
                    boolean clearedTokens = saveServerAddress(addr, vh, vfp);
                    Toast.makeText(this, "已自动连接小主机 "
                            + vh + "（" + addr + "）"
                            + (clearedTokens ? "，请重新加入家庭" : ""),
                            Toast.LENGTH_LONG).show();
                    checkChatConnection();
                    autoPickRunning = false;
                } else if (rememberAlternateAddress(addr, vh, vfp)) {
                    Toast.makeText(this,
                            "已保存组网备用地址，离家后会自动切换连接",
                            Toast.LENGTH_SHORT).show();
                    autoPickRunning = false;
                } else {
                    // 验签通过但与当前小主机对不上（别的家庭的机器）：
                    // 记入已试集合免得每轮重验，继续看下一个对端
                    autoPickTriedAddrs.add(addr);
                    verifyPeerCandidate(candidates, idx + 1);
                }
            });
        });
    }

    /** 启动后 15 秒仍无 /uistatus，或进程已退出，显示明确错误。 */
    protected void checkStartTimeout() {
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
                    : "启动超时：agent 未能启动，请安装完整版 APK 后重试");
            startRequestedAt = 0;
            refreshButtons();
        }
    }

}
