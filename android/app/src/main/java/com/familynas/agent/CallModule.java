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
/** 模块：CallModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class CallModule extends MediaModule {
    protected void showCallPlaceholder(boolean video) {
        showCallPlaceholder(video, null);
    }

    /**
     * 通话界面占位。invitees 非空表示多人视频聊天（家庭页勾选联系人邀请），
     * 界面显示被邀请人头像与名单；真实邀请信令随 WebRTC 后续接入。
     */
    protected void showCallPlaceholder(boolean video, java.util.List<String> invitees) {
        if (callDialog != null && callDialog.isShowing()) return;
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

    protected Button callBtn(String label) {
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

    protected void tickCallPlaceholder() {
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

    protected void endCallPlaceholder() {
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        addSystemMsg(callInvitees.isEmpty()
                ? "通话已结束（界面占位，WebRTC 后续接入）"
                : "多人视频聊天已结束（已邀请：" + String.join("、", callInvitees)
                        + "；界面占位，WebRTC 后续接入）");
        callInvitees.clear();
    }

}
