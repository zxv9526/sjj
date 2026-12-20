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
                    if (!base.equals(serverBase())) return;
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
                    if (!base.equals(serverBase())) return;
                    if (contactNames.isEmpty())
                        contactsEmptyDesc = "连不上小主机，确认开机后重新进入本页";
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
                if (code < 200 || code >= 300) throw new Exception(body);
                String ft = new JSONObject(body).optString("family_token");
                if (ft.isEmpty()) throw new Exception("empty family_token");
                handler.post(() -> {
                    // 加入途中服务器被切换：令牌属于旧服务器，不能存到新服务器名下
                    if (!base.equals(serverBase())) {
                        Toast.makeText(this, "服务器已切换，请重新加入家庭",
                                Toast.LENGTH_LONG).show();
                        return;
                    }
                    SharedPreferences.Editor e =
                            getSharedPreferences(PREFS, MODE_PRIVATE).edit();
                    e.putString(KEY_NAME, name);
                    putSecret(e, KEY_FAMILY_TOKEN, ft);
                    putSecret(e, KEY_AGENT_TOKEN, pairingToken);
                    e.apply();
                    Toast.makeText(this, "已加入家庭", Toast.LENGTH_SHORT).show();
                    // 不重置消息游标：同服务器重新加入时重置会全量重拉并重复渲染；
                    // 换服务器时 saveServerAddress 已清游标/缓存
                    pollMessages();
                    loadMembers();
                });
            } catch (Exception e) {
                handler.post(() -> Toast.makeText(this,
                        "加入失败，请确认地址和配对令牌", Toast.LENGTH_SHORT).show());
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
        // 语音/视频入口（自己不显示）：WebRTC 未接入，明确标注即将推出
        if (!me) {
            row.addView(callEntryBtn("📞 语音", name, false));
            row.addView(callEntryBtn("📹 视频", name, true));
        }
        return row;
    }

    /** 家人卡片通话入口按钮；点击只提示即将推出，不假装能拨通。 */
    protected TextView callEntryBtn(String label, String name, boolean video) {
        TextView b = text(label, SP_SUB + 1, GREEN, true);
        b.setGravity(Gravity.CENTER);
        b.setBackground(roundBg(cNavSel, 20));
        b.setMinHeight(dp(touchDp(TOUCH_MIN)));
        b.setPadding(dp(14), dp(10), dp(14), dp(10));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT,
                LinearLayout.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(8);
        b.setLayoutParams(lp);
        b.setOnClickListener(v -> new AlertDialog.Builder(this)
                .setTitle((video ? "视频" : "语音") + "通话即将推出")
                .setMessage("和" + name + "的" + (video ? "视频" : "语音")
                        + "通话功能正在开发（WebRTC 接入后开通），"
                        + "现在还不能拨打。先在聊天页发消息或语音条吧。")
                .setPositiveButton("知道了", null)
                .show());
        return b;
    }

}
