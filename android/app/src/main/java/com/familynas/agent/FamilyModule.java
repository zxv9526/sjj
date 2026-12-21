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
/** 模块：FamilyModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class FamilyModule extends ChatModule {
    private boolean loadingMembers;
    private TextView systemStatusText;
    private Button systemSwitchBtn;
    private String currentSystem = "";
    private boolean switchingSystem;
    private int systemStatusSeq; // 刷新序号：旧请求结果不覆盖新一轮
    private Button winOptBtn;
    private Button winOptRollbackBtn;
    private String lastWinOptRecordId = "";
    private boolean optimizingWindows;
    // 与 agent 白名单目录一致（agent/win_optimize.go）：只传 id，
    // 服务端再按白名单校验，APK 不能传任意命令/服务名。
    private static final String[][] WIN_OPT_CATALOG = {
            {"fast_startup_off", "关闭快速启动（双系统推荐）", "1"},
            {"power_high_performance", "电源计划：高性能", "1"},
            {"startup_bloat_off", "关闭常见非必需自启", "1"},
            {"widgets_off", "关闭资讯小组件", "1"},
            {"background_apps_off", "关闭后台应用", "0"},
            {"game_bar_off", "关闭 Xbox Game Bar", "0"},
            {"visual_effects_performance", "视觉效果偏性能", "0"},
            {"services_bloat_off", "停用非必需服务（Xbox/地图/传真等）", "0"},
            {"preinstalled_apps_remove", "卸载常见预装推广应用（仅当前用户）", "0"},
            {"hibernation_off", "关闭休眠释放空间", "0"},
    };

    protected void loadMembers() {
        String base = serverBase();
        if (membersList == null || loadingMembers) return;
        if (base.isEmpty()) {
            contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
            renderContacts();
            return;
        }
        loadingMembers = true;
        ioExecute(() -> {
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
                    loadingMembers = false;
                    if (!isKnownServerBase(base)) return;
                    contactNames.clear();
                    contactNames.addAll(names);
                    contactDescs.clear();
                    contactDescs.addAll(descs);
                    contactsEmptyDesc = "在设置页加入家庭后，家人会出现在这里";
                    renderContacts();
                });
            } catch (Exception e) {
                handler.post(() -> {
                    loadingMembers = false;
                    if (!isKnownServerBase(base)) return;
                    if (contactNames.isEmpty())
                        contactsEmptyDesc = connErrorLabel(e)
                                + "。处理后重新进入本页";
                    renderContacts();
                });
            }
        });
    }

    /** 家庭页联系人列表渲染：只显示联系人，无联系人时显示空状态（点按去设置页）。 */
    protected void renderContacts() {
        if (membersList == null) return;
        membersList.removeAllViews();
        membersList.addView(text("联系人"
                + (contactNames.isEmpty() ? "" : "（" + contactNames.size() + "人）"),
                18, cText, true));
        if (contactNames.isEmpty()) {
            membersList.addView(emptyState("暂无联系人", contactsEmptyDesc,
                    "去设置加入家庭", () -> showPage(4)));
            return;
        }
        for (int i = 0; i < contactNames.size(); i++) {
            membersList.addView(memberRow(contactNames.get(i),
                    i < contactDescs.size() ? contactDescs.get(i) : "已加入家庭"));
        }
    }

    /** 用配对令牌加入家庭，换成员令牌保存。 */
    protected void joinFamily() {
        if (nameInput == null || tokenInput == null) return;
        String base = serverBase();
        String name = nameInput.getText().toString().trim();
        String at = tokenInput.getText().toString().trim();
        if (at.isEmpty()) at = pref(KEY_AGENT_TOKEN);
        if (base.isEmpty() || name.isEmpty() || at.isEmpty()) {
            Toast.makeText(this, "请填服务器地址、你的名字和配对令牌", Toast.LENGTH_SHORT).show();
            return;
        }
        final String pairingToken = at;
        ioExecute(() -> {
            HttpURLConnection c = null;
            try {
                c = openConn(base + "/api/members");
                c.setRequestMethod("POST"); c.setDoOutput(true);
                c.setConnectTimeout(3000); c.setReadTimeout(3000);
                c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
                c.setRequestProperty("X-Agent-Token", pairingToken);
                JSONObject o = new JSONObject(); o.put("name", name);
                try (OutputStream out = c.getOutputStream()) {
                    out.write(o.toString().getBytes(StandardCharsets.UTF_8));
                }
                int code = c.getResponseCode();
                InputStream respIn = code < 300 ? c.getInputStream() : c.getErrorStream();
                String body = respIn == null ? "" : new String(
                        readAllBytesCompat(respIn), StandardCharsets.UTF_8);
                if (code < 200 || code >= 300) throw new HttpStatusException(code);
                JSONObject joined = new JSONObject(body);
                String ft = joined.optString("family_token");
                if (ft.isEmpty()) throw new Exception("empty family_token");
                // 服务端给了成员 id 就保存：判“我的消息”认 id 不认名字
                String memberId = memberIdOf(joined);
                if (memberId.isEmpty()) memberId = joined.optString("id").trim();
                final String joinedMemberId = memberId;
                handler.post(() -> {
                    // 加入途中服务器被切换：令牌属于旧服务器，不能存到新服务器名下
                    if (!isKnownServerBase(base)) {
                        Toast.makeText(this, "服务器已切换，请重新加入家庭",
                                Toast.LENGTH_LONG).show();
                        return;
                    }
                    SharedPreferences.Editor e =
                            getSharedPreferences(PREFS, MODE_PRIVATE).edit();
                    e.putString(KEY_NAME, name);
                    putSecret(e, KEY_FAMILY_TOKEN, ft);
                    putSecret(e, KEY_AGENT_TOKEN, pairingToken);
                    if (!joinedMemberId.isEmpty()) {
                        e.putString(KEY_MEMBER_ID, joinedMemberId);
                    }
                    e.apply();
                    Toast.makeText(this, "已加入家庭", Toast.LENGTH_SHORT).show();
                    // 不重置消息游标：同服务器重新加入时重置会全量重拉并重复渲染；
                    // 换服务器时 saveServerAddress 已清游标/缓存
                    pollMessages();
                    loadMembers();
                });
            } catch (Exception e) {
                int code = httpStatusOf(e);
                String msg = code == 401 || code == 403
                        ? "加入失败：配对令牌不对，或远程控制已暂停（"
                                + code + "），请核对令牌后重试"
                        : code > 0
                                ? "加入失败：小主机返回错误（" + code + "），稍后再试"
                                : "加入失败：连不上小主机，请确认地址正确、"
                                        + "小主机已开机且手机连同一 WiFi 或组网已连接";
                handler.post(() -> Toast.makeText(this, msg,
                        Toast.LENGTH_LONG).show());
            } finally {
                if (c != null) c.disconnect();
            }
        });
    }

    /** 探测小主机聊天服务；地址未填或连不上时提示未连接。 */
    protected LinearLayout buildFamilyPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(cBg);
        page.addView(pageTitle("家庭"));

        LinearLayout top = new LinearLayout(this);
        top.setOrientation(LinearLayout.VERTICAL);
        top.setPadding(dp(20), 0, dp(20), 0);
        Button multiVideoBtn = button("📹 多人视频聊天（开发中）", GREEN, Color.WHITE);
        ((LinearLayout.LayoutParams) multiVideoBtn.getLayoutParams()).topMargin = dp(4);
        multiVideoBtn.setOnClickListener(v -> showMultiVideoInvite());
        top.addView(multiVideoBtn);
        top.addView(buildSystemCard());
        page.addView(top);
        loadSystemStatus();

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

    /** 双系统卡片：当前系统 + 长按切换（防误触）。切换走 danger plan
     *  本机确认 + BootNext 一次性，失败即停、切错下次重启回默认。 */
    protected LinearLayout buildSystemCard() {
        LinearLayout card = card();
        LinearLayout.LayoutParams clp = (LinearLayout.LayoutParams) card.getLayoutParams();
        clp.topMargin = dp(12); clp.leftMargin = 0; clp.rightMargin = 0; // 外层已有边距
        card.addView(text("小主机系统", 18, cText, true));
        systemStatusText = text("正在读取当前系统…", 15, cSub, false);
        systemStatusText.setPadding(0, dp(6), 0, dp(10));
        card.addView(systemStatusText);
        systemSwitchBtn = button("长按切换系统（先连接小主机）", GREEN, Color.WHITE);
        systemSwitchBtn.setEnabled(false); // 当前系统未知/离线时禁用，不弹假确认
        systemSwitchBtn.setOnClickListener(v -> Toast.makeText(this,
                "请长按按钮切换，避免误触", Toast.LENGTH_SHORT).show());
        systemSwitchBtn.setOnLongClickListener(v -> {
            confirmSwitchSystem();
            return true;
        });
        card.addView(systemSwitchBtn);
        // Windows 精简优化入口：性能达标刷双系统时，保留的 Windows
        // 做可逆精简（保留原授权、不刷第三方精简镜像）。只有当前
        // 是 Windows 时可用；分级是否达标由小主机 dry-run 判定，
        // 未达标会如实回原因，不弹假确认。未经真机验证。
        winOptBtn = button("Windows 精简优化（先连接小主机）", GREEN, Color.WHITE);
        ((LinearLayout.LayoutParams) winOptBtn.getLayoutParams()).topMargin = dp(10);
        winOptBtn.setEnabled(false);
        winOptBtn.setAlpha(0.45f);
        winOptBtn.setOnClickListener(v -> showWinOptimizeOptions());
        card.addView(winOptBtn);
        winOptRollbackBtn = button("回滚上次精简优化", GREEN, Color.WHITE);
        ((LinearLayout.LayoutParams) winOptRollbackBtn.getLayoutParams()).topMargin = dp(10);
        winOptRollbackBtn.setVisibility(View.GONE);
        winOptRollbackBtn.setOnClickListener(v -> confirmWinOptimizeRollback());
        card.addView(winOptRollbackBtn);
        TextView winOptNote = text("精简优化保留原 Windows 与授权，不刷第三方精简镜像；"
                + "双系统检测分级达标才提供，执行前建还原点并保存快照、可回滚，"
                + "还需在小主机屏幕上确认。未经真机验证。", 13, cSub, false);
        winOptNote.setPadding(0, dp(8), 0, 0);
        card.addView(winOptNote);
        return card;
    }

    protected String systemName(String s) {
        if ("debian".equals(s)) return "Debian（家庭 NAS）";
        if ("windows".equals(s)) return "Windows（原系统）";
        return s == null || s.isEmpty() ? "未知" : s;
    }

    /** 每次进家庭页刷新当前系统；未知/离线时禁用长按切换并提示先连接。 */
    protected void loadSystemStatus() {
        if (systemStatusText == null || switchingSystem) return;
        String base = serverBase();
        final int seq = ++systemStatusSeq;
        if (base.isEmpty()) {
            currentSystem = "";
            systemStatusText.setText("还没连接小主机，先在设置页连接后再切换系统");
            setSystemSwitchEnabled(false, "长按切换系统（先连接小主机）");
            return;
        }
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/system/status?detect=0"));
                String cur = o.optString("current_system").trim();
                String optRecordId = "";
                boolean optCanRollback = false;
                try {
                    JSONObject wo = new JSONObject(httpGet(
                            base + "/system/windows/optimize/status"));
                    JSONObject last = wo.optJSONObject("last_record");
                    if (last != null) {
                        optRecordId = last.optString("id").trim();
                        optCanRollback = last.optBoolean("can_rollback");
                    }
                } catch (Exception ignored) {
                    // 旧版小主机无此接口：不显示回滚入口，优化按钮
                    // 点了会如实报连不上/未就绪，不假装可用
                }
                final String lastRecordId = optRecordId;
                final boolean canRollback = optCanRollback;
                handler.post(() -> {
                    if (seq != systemStatusSeq || switchingSystem
                            || !isKnownServerBase(base)
                            || systemStatusText == null) return;
                    if (!"debian".equals(cur) && !"windows".equals(cur)) {
                        // 读不到可信的当前系统：不猜、不给切换入口
                        currentSystem = "";
                        systemStatusText.setText("读不到当前系统（小主机离线或未装双系统），"
                                + "先确认连接后再切换");
                        setSystemSwitchEnabled(false, "长按切换系统（先连接小主机）");
                        return;
                    }
                    currentSystem = cur;
                    lastWinOptRecordId = canRollback ? lastRecordId : "";
                    updateWinOptButtons();
                    String other = "debian".equals(cur) ? "windows" : "debian";
                    systemStatusText.setText("当前：" + systemName(cur)
                            + "\n长按下方按钮可切换到 " + systemName(other)
                            + "，小主机会重启，约 1-2 分钟后恢复");
                    setSystemSwitchEnabled(true,
                            "长按切换到 " + systemName(other));
                });
            } catch (Exception e) {
                handler.post(() -> {
                    if (seq != systemStatusSeq || switchingSystem
                            || systemStatusText == null) return;
                    currentSystem = "";
                    systemStatusText.setText(httpStatusOf(e) > 0
                            ? "读不到当前系统：" + connErrorLabel(e)
                            : "读不到当前系统（小主机离线或未装双系统），"
                                    + "先确认连接后再切换");
                    setSystemSwitchEnabled(false, "长按切换系统（先连接小主机）");
                });
            }
        });
    }

    protected void setSystemSwitchEnabled(boolean enabled, String label) {
        if (systemSwitchBtn == null) return;
        systemSwitchBtn.setEnabled(enabled);
        systemSwitchBtn.setAlpha(enabled ? 1f : 0.45f);
        if (label != null) systemSwitchBtn.setText(label);
        updateWinOptButtons();
    }

    /** 精简优化按钮只在当前 Windows 且未忙碌时可用；回滚按钮
     *  只在有可回滚记录时显示。当前系统未知/离线一律禁用。 */
    protected void updateWinOptButtons() {
        if (winOptBtn == null) return;
        boolean isWin = "windows".equals(currentSystem);
        boolean en = isWin && !optimizingWindows && !switchingSystem;
        winOptBtn.setEnabled(en);
        winOptBtn.setAlpha(en ? 1f : 0.45f);
        winOptBtn.setText(optimizingWindows ? "正在精简优化…"
                : isWin ? "Windows 精简优化（双系统达标时）"
                : "debian".equals(currentSystem)
                        ? "Windows 精简优化（切到 Windows 后可用）"
                        : "Windows 精简优化（先连接小主机）");
        if (winOptRollbackBtn != null) {
            boolean show = isWin && !lastWinOptRecordId.isEmpty();
            winOptRollbackBtn.setVisibility(show ? View.VISIBLE : View.GONE);
            winOptRollbackBtn.setEnabled(en);
            winOptRollbackBtn.setAlpha(en ? 1f : 0.45f);
        }
    }

    protected void showWinOptimizeOptions() {
        if (optimizingWindows || !"windows".equals(currentSystem)) {
            Toast.makeText(this, "请先连接小主机并切到 Windows 再精简优化",
                    Toast.LENGTH_LONG).show();
            loadSystemStatus();
            return;
        }
        String[] labels = new String[WIN_OPT_CATALOG.length];
        boolean[] checked = new boolean[WIN_OPT_CATALOG.length];
        for (int i = 0; i < WIN_OPT_CATALOG.length; i++) {
            labels[i] = WIN_OPT_CATALOG[i][1];
            checked[i] = "1".equals(WIN_OPT_CATALOG[i][2]);
        }
        new AlertDialog.Builder(this)
                .setTitle("Windows 精简优化")
                .setMultiChoiceItems(labels, checked,
                        (d, which, isChecked) -> checked[which] = isChecked)
                .setPositiveButton("下一步", (d, w) -> {
                    org.json.JSONArray options = new org.json.JSONArray();
                    StringBuilder names = new StringBuilder();
                    for (int i = 0; i < WIN_OPT_CATALOG.length; i++) {
                        if (!checked[i]) continue;
                        options.put(WIN_OPT_CATALOG[i][0]);
                        if (names.length() > 0) names.append("、");
                        names.append(WIN_OPT_CATALOG[i][1]);
                    }
                    if (options.length() == 0) {
                        Toast.makeText(this, "至少选择一项", Toast.LENGTH_SHORT).show();
                        return;
                    }
                    new AlertDialog.Builder(this)
                            .setTitle("确认精简优化？")
                            .setMessage("将做：" + names
                                    + "\n保留原 Windows 与授权，不刷第三方精简镜像。"
                                    + "小主机会先检测双系统分级是否达标，未达标不执行；"
                                    + "达标后先建系统还原点并保存快照（建不成就中止），"
                                    + "可按记录回滚。确认后还需在小主机屏幕上点一次确认。"
                                    + "\n未经真机验证。")
                            .setPositiveButton("确认优化",
                                    (d2, w2) -> runWinOptimize(options))
                            .setNegativeButton("取消", null)
                            .show();
                })
                .setNegativeButton("取消", null)
                .show();
    }

    protected void confirmWinOptimizeRollback() {
        if (optimizingWindows || lastWinOptRecordId.isEmpty()) return;
        new AlertDialog.Builder(this)
                .setTitle("回滚精简优化？")
                .setMessage("按优化记录 " + lastWinOptRecordId
                        + " 逐项还原 Windows 设置。确认后还需在小主机屏幕上点一次确认。")
                .setPositiveButton("确认回滚", (d, w) -> runWinOptimizeRollback())
                .setNegativeButton("取消", null)
                .show();
    }

    /** 等小主机本机弹窗确认，返回 ack nonce；拒绝/超时/换服务器抛错。 */
    protected String pollInstructNonce(String base, String what) throws Exception {
        for (int i = 0; i < 60; i++) {
            Thread.sleep(3000);
            if (!isKnownServerBase(base))
                throw new Exception("服务器地址已变化，已停止" + what);
            JSONObject st = new JSONObject(httpGet(base + "/phone/instruct/status"));
            if (st.optBoolean("rejected")) throw new Exception("小主机上已拒绝" + what);
            if (st.optBoolean("acked")) {
                String nonce = st.optString("ack_nonce");
                if (!nonce.isEmpty()) return nonce;
            }
        }
        throw new Exception("等待小主机确认超时，未" + what);
    }

    /** 优化流程：dry-run（分级+快照+plan）→ 推 danger 弹窗 →
     *  等本机确认 → 正式执行（建还原点+记录+逐项优化）。 */
    protected void runWinOptimize(org.json.JSONArray options) {
        String base = serverBase();
        if (base.isEmpty() || optimizingWindows) return;
        optimizingWindows = true;
        updateWinOptButtons();
        if (systemStatusText != null) systemStatusText.setText("正在检测分级并准备精简优化…");
        ioExecute(() -> {
            try {
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止优化");
                JSONObject dry = new JSONObject(httpPostJsonTimeout(
                        base + "/system/windows/optimize",
                        new JSONObject().put("options", options).put("dry_run", true),
                        120000));
                if (!dry.optBoolean("ok"))
                    throw new Exception(dry.optString("error", "未达双系统分级，未优化"));
                JSONObject plan = dry.getJSONObject("required_plan");
                String planId = dry.getString("plan_id");
                JSONObject ins = new JSONObject(httpPostJson(base + "/phone/instruct",
                        new JSONObject().put("danger", true).put("plan", plan)
                                .put("note", "APK 发起 Windows 精简优化")));
                int instructId = ins.getInt("id");
                handler.post(() -> {
                    if (systemStatusText != null)
                        systemStatusText.setText("请在小主机屏幕上点确认，确认后自动精简优化…");
                });
                String nonce = pollInstructNonce(base, "优化");
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止优化");
                JSONObject res = new JSONObject(httpPostJsonTimeout(
                        base + "/system/windows/optimize",
                        new JSONObject().put("options", options)
                                .put("instruct_id", instructId)
                                .put("plan_id", planId).put("ack_nonce", nonce),
                        300000));
                if (!res.optBoolean("ok"))
                    throw new Exception(res.optString("error", "精简优化未完全成功"));
                handler.post(() -> {
                    optimizingWindows = false;
                    if (systemStatusText != null)
                        systemStatusText.setText("Windows 精简优化已完成（记录 "
                                + res.optString("record_id")
                                + "，可回滚）；部分项可能需重启后完全生效");
                    loadSystemStatus();
                });
            } catch (Exception e) {
                handler.post(() -> {
                    optimizingWindows = false;
                    updateWinOptButtons();
                    if (systemStatusText != null)
                        systemStatusText.setText("精简优化未执行："
                                + (httpStatusOf(e) > 0 ? connErrorLabel(e)
                                        : e.getMessage()));
                });
            }
        });
    }

    protected void runWinOptimizeRollback() {
        String base = serverBase();
        String recordId = lastWinOptRecordId;
        if (base.isEmpty() || recordId.isEmpty() || optimizingWindows) return;
        optimizingWindows = true;
        updateWinOptButtons();
        if (systemStatusText != null) systemStatusText.setText("正在准备回滚精简优化…");
        ioExecute(() -> {
            try {
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止回滚");
                JSONObject dry = new JSONObject(httpPostJsonTimeout(
                        base + "/system/windows/optimize/rollback",
                        new JSONObject().put("record_id", recordId).put("dry_run", true),
                        60000));
                if (!dry.optBoolean("ok"))
                    throw new Exception(dry.optString("error", "无可回滚记录"));
                JSONObject plan = dry.getJSONObject("required_plan");
                String planId = dry.getString("plan_id");
                JSONObject ins = new JSONObject(httpPostJson(base + "/phone/instruct",
                        new JSONObject().put("danger", true).put("plan", plan)
                                .put("note", "APK 发起回滚 Windows 精简优化")));
                int instructId = ins.getInt("id");
                handler.post(() -> {
                    if (systemStatusText != null)
                        systemStatusText.setText("请在小主机屏幕上点确认，确认后自动回滚…");
                });
                String nonce = pollInstructNonce(base, "回滚");
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止回滚");
                JSONObject res = new JSONObject(httpPostJsonTimeout(
                        base + "/system/windows/optimize/rollback",
                        new JSONObject().put("record_id", recordId)
                                .put("instruct_id", instructId)
                                .put("plan_id", planId).put("ack_nonce", nonce),
                        300000));
                if (!res.optBoolean("ok"))
                    throw new Exception(res.optString("error", "回滚未完全成功"));
                handler.post(() -> {
                    optimizingWindows = false;
                    lastWinOptRecordId = "";
                    if (systemStatusText != null)
                        systemStatusText.setText("已回滚 Windows 精简优化；部分项可能需重启后完全生效");
                    loadSystemStatus();
                });
            } catch (Exception e) {
                handler.post(() -> {
                    optimizingWindows = false;
                    updateWinOptButtons();
                    if (systemStatusText != null)
                        systemStatusText.setText("回滚未执行："
                                + (httpStatusOf(e) > 0 ? connErrorLabel(e)
                                        : e.getMessage()));
                });
            }
        });
    }

    protected void confirmSwitchSystem() {
        if (switchingSystem) return;
        if (!"debian".equals(currentSystem)
                && !"windows".equals(currentSystem)) {
            // 当前系统未知/离线：不弹假确认，先连接并刷新状态
            Toast.makeText(this, "还不知道当前系统，请先连接小主机再切换",
                    Toast.LENGTH_LONG).show();
            loadSystemStatus();
            return;
        }
        String target = "debian".equals(currentSystem) ? "windows" : "debian";
        new AlertDialog.Builder(this)
                .setTitle("切换到 " + systemName(target) + "？")
                .setMessage("小主机会重启进入 " + systemName(target)
                        + "。切换只生效一次，目标系统起不来时下次重启自动回默认系统，不会进不去。"
                        + "\n确认后还需在小主机屏幕上点一次确认。")
                .setPositiveButton("确认切换", (d, w) -> switchSystem(target))
                .setNegativeButton("取消", null)
                .show();
    }

    /** 切换流程：dry-run 拿 plan → 推 danger 弹窗 → 等本机确认 → 执行+重启。 */
    protected void switchSystem(String target) {
        String base = serverBase();
        if (base.isEmpty()) return;
        switchingSystem = true;
        setSystemSwitchEnabled(false, "正在切换…");
        if (systemStatusText != null) systemStatusText.setText("正在准备切换…");
        ioExecute(() -> {
            try {
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止切换");
                JSONObject dry = new JSONObject(httpPostJson(base + "/system/switch",
                        new JSONObject().put("target", target).put("dry_run", true)
                                .put("reboot", true)));
                if (!dry.optBoolean("ok"))
                    throw new Exception(dry.optString("error", "双系统未就绪"));
                JSONObject plan = dry.getJSONObject("required_plan");
                String planId = dry.getString("plan_id");
                JSONObject ins = new JSONObject(httpPostJson(base + "/phone/instruct",
                        new JSONObject().put("danger", true).put("plan", plan)
                                .put("note", "APK 发起切换系统")));
                int instructId = ins.getInt("id");
                handler.post(() -> {
                    if (systemStatusText != null)
                        systemStatusText.setText("请在小主机屏幕上点确认，确认后自动切换重启…");
                });
                String nonce = "";
                for (int i = 0; i < 60 && nonce.isEmpty(); i++) {
                    Thread.sleep(3000);
                    // 轮询期间服务器地址变了（换了小主机）：立即停，
                    // 不把旧机器的确认 nonce 用到新地址上
                    if (!isKnownServerBase(base))
                        throw new Exception("服务器地址已变化，已停止切换");
                    JSONObject st = new JSONObject(
                            httpGet(base + "/phone/instruct/status"));
                    if (st.optBoolean("rejected")) throw new Exception("小主机上已拒绝切换");
                    if (st.optBoolean("acked")) nonce = st.optString("ack_nonce");
                }
                if (nonce.isEmpty()) throw new Exception("等待小主机确认超时，未切换");
                JSONObject req = new JSONObject().put("target", target)
                        .put("reboot", true).put("instruct_id", instructId)
                        .put("plan_id", planId).put("ack_nonce", nonce);
                if (!isKnownServerBase(base))
                    throw new Exception("服务器地址已变化，已停止切换");
                JSONObject res = new JSONObject(httpPostJson(base + "/system/switch", req));
                if (!res.optBoolean("ok"))
                    throw new Exception(res.optString("error", "切换失败"));
                handler.post(() -> {
                    switchingSystem = false;
                    currentSystem = ""; // 重启中状态未知，刷新前不给切换入口
                    setSystemSwitchEnabled(false, "长按切换系统（先连接小主机）");
                    if (systemStatusText != null)
                        systemStatusText.setText("已开始重启切换到 " + systemName(target)
                                + "，约 1-2 分钟后重新进入本页查看当前系统");
                });
            } catch (Exception e) {
                handler.post(() -> {
                    switchingSystem = false;
                    if (systemStatusText != null)
                        systemStatusText.setText("切换未执行："
                                + (httpStatusOf(e) > 0 ? connErrorLabel(e)
                                        : e.getMessage())
                                + "（重新进入本页会刷新当前系统）");
                    // 保留错误文案不被刷新覆盖；按钮按已知当前系统恢复可用
                    boolean known = "debian".equals(currentSystem)
                            || "windows".equals(currentSystem);
                    setSystemSwitchEnabled(known, known
                            ? "长按切换到 " + systemName(
                                    "debian".equals(currentSystem)
                                            ? "windows" : "debian")
                            : "长按切换系统（先连接小主机）");
                });
            }
        });
    }

    protected String httpPostJson(String url, JSONObject body) throws Exception {
        return httpPostJsonTimeout(url, body, 15000);
    }

    protected String httpPostJsonTimeout(String url, JSONObject body,
                                         int readTimeoutMs) throws Exception {
        HttpURLConnection c = openConn(url);
        try {
            c.setRequestMethod("POST"); c.setDoOutput(true);
            c.setConnectTimeout(5000); c.setReadTimeout(readTimeoutMs);
            c.setRequestProperty("Content-Type", "application/json; charset=utf-8");
            authHeaders(c);
            try (OutputStream out = c.getOutputStream()) {
                out.write(body.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            InputStream in = code < 300 ? c.getInputStream() : c.getErrorStream();
            String resp = in == null ? "" : new String(
                    readAllBytesCompat(in), StandardCharsets.UTF_8);
            if (code < 200 || code >= 300) throw new HttpStatusException(code);
            return resp;
        } finally {
            c.disconnect();
        }
    }

    /** 多人视频聊天：勾选联系人（不含自己），确认后邀请所选联系人进入通话界面。 */
    protected void showMultiVideoInvite() {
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
                .setTitle("多人视频聊天（开发中，勾选要邀请的联系人）")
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
    protected void updateInviteButtons(AlertDialog dialog, boolean[] checked) {
        int count = 0;
        for (boolean c : checked) if (c) count++;
        Button inviteBtn = dialog.getButton(DialogInterface.BUTTON_POSITIVE);
        inviteBtn.setEnabled(count > 0);
        inviteBtn.setText(count == 0 ? "请选择联系人" : "邀请 " + count + " 人");
        dialog.getButton(DialogInterface.BUTTON_NEUTRAL)
                .setText(count == checked.length ? "取消全选" : "全选");
    }

    protected View memberRow(String name, String desc) {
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
        col.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        boolean me = name.equals(pref(KEY_NAME));
        col.addView(text(name + (me ? "（我）" : ""), 17, cText, true));
        col.addView(text(desc, 14, cSub, false));
        row.addView(col);
        // 语音/视频入口（自己不显示）：WebRTC 未接入，按钮直接标注开发中
        if (!me) {
            row.addView(callEntryBtn("📞 语音（开发中）", name, false));
            row.addView(callEntryBtn("📹 视频（开发中）", name, true));
        }
        return row;
    }

    /** 家人卡片通话入口按钮（标注开发中）；点击只提示开发中，不假装能拨通。 */
    protected TextView callEntryBtn(String label, String name, boolean video) {
        TextView b = text(label, SP_SUB + 1, GREEN, true);
        b.setGravity(Gravity.CENTER);
        b.setBackground(roundBg(cNavSel, 20));
        b.setMinHeight(dp(TOUCH_MIN));
        b.setPadding(dp(14), dp(10), dp(14), dp(10));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(8);
        b.setLayoutParams(lp);
        b.setOnClickListener(v -> new AlertDialog.Builder(this)
                .setTitle((video ? "视频" : "语音") + "通话开发中")
                .setMessage("和" + name + "的" + (video ? "视频" : "语音")
                        + "通话功能正在开发（WebRTC 接入后开通），"
                        + "现在还不能拨打。先在聊天页发消息或语音条吧。")
                .setPositiveButton("知道了", null)
                .show());
        return b;
    }

}
