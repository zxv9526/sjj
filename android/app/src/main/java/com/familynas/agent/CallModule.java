package com.familynas.agent;

import android.app.AlertDialog;
import android.graphics.Color;
import android.view.Gravity;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;

/** 模块：通话占位（开发中）。继承链见 README 维护说明。 */
abstract class CallModule extends MediaModule {
    protected void showCallPlaceholder(boolean video) {
        showCallPlaceholder(video, null);
    }

    /**
     * 通话功能开发中的诚实占位：只展示界面预览，明确说明尚未接通、
     * 没有呼叫任何人、不使用麦克风/摄像头，也不申请任何权限
     * （CAMERA 权限已从 manifest 移除，真实通话接入时再按需申请）。
     * 静音/扬声器/摄像头按钮为禁用态，点击不会假装生效；无通话计时。
     * invitees 非空表示多人视频聊天勾选的联系人，仅展示名单，不发邀请。
     */
    protected void showCallPlaceholder(boolean video, java.util.List<String> invitees) {
        if (callDialog != null && callDialog.isShowing()) return;
        callInvitees.clear();
        if (invitees != null) callInvitees.addAll(invitees);
        boolean group = !callInvitees.isEmpty();
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setGravity(Gravity.CENTER_HORIZONTAL);
        col.setPadding(dp(24), dp(28), dp(24), dp(16));
        col.setBackgroundColor(Color.parseColor("#1F2937"));
        if (group) {
            LinearLayout avRow = new LinearLayout(this);
            avRow.setOrientation(LinearLayout.HORIZONTAL);
            avRow.setGravity(Gravity.CENTER);
            int shown = Math.min(callInvitees.size(), 5);
            for (int k = 0; k < shown; k++) {
                TextView av = avatarView(callInvitees.get(k), 56);
                av.setTextSize(22);
                LinearLayout.LayoutParams alp =
                        new LinearLayout.LayoutParams(dp(56), dp(56));
                alp.leftMargin = dp(4); alp.rightMargin = dp(4);
                av.setLayoutParams(alp);
                avRow.addView(av);
            }
            if (callInvitees.size() > shown) {
                TextView more = text("+" + (callInvitees.size() - shown),
                        16, Color.WHITE, true);
                more.setGravity(Gravity.CENTER);
                more.setBackground(roundBg(Color.parseColor("#374151"), 28));
                LinearLayout.LayoutParams mlp =
                        new LinearLayout.LayoutParams(dp(56), dp(56));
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
        TextView title = text((group ? "多人视频聊天"
                : (video ? "视频通话" : "语音通话")) + "（开发中）",
                22, Color.WHITE, true);
        title.setPadding(0, dp(16), 0, 0);
        col.addView(title);
        if (group) {
            TextView names = text("已勾选：" + String.join("、", callInvitees)
                    + "（尚未发出邀请）", 15, Color.parseColor("#D1D5DB"), false);
            names.setGravity(Gravity.CENTER);
            names.setPadding(0, dp(8), 0, 0);
            col.addView(names);
        }
        if (video) {
            TextView preview = text("摄像头预览（开发中，摄像头未开启）", 15,
                    Color.parseColor("#D1D5DB"), false);
            preview.setGravity(Gravity.CENTER);
            preview.setBackground(roundBg(Color.parseColor("#374151"), 12));
            preview.setPadding(dp(40), dp(36), dp(40), dp(36));
            preview.setLayoutParams(matchWrap(16));
            col.addView(preview);
        }
        TextView status = text("通话功能还在开发中，现在只是界面预览：\n"
                + "没有呼叫任何人，也不会使用麦克风或摄像头。\n"
                + "先用聊天页发文字、语音消息、图片和文件。",
                15, Color.parseColor("#D1D5DB"), false);
        status.setGravity(Gravity.CENTER);
        status.setPadding(0, dp(12), 0, 0);
        col.addView(status);
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER);
        row.setPadding(0, dp(22), 0, 0);
        row.addView(disabledCallBtn("静音（开发中）"));
        row.addView(disabledCallBtn("扬声器（开发中）"));
        if (video) row.addView(disabledCallBtn("摄像头（开发中）"));
        col.addView(row);
        Button closeBtn = button("关闭预览", Color.parseColor("#DC2626"), Color.WHITE);
        closeBtn.setOnClickListener(v -> endCallPlaceholder());
        col.addView(closeBtn);
        callDialog = new AlertDialog.Builder(this).setView(col)
                .setCancelable(true).create();
        callDialog.setOnCancelListener(d -> {
            callDialog = null;
            callInvitees.clear();
        });
        callDialog.show();
    }

    /** 开发中禁用的通话控制按钮：灰显且不可点，不假装静音/扬声器生效。 */
    protected Button disabledCallBtn(String label) {
        Button b = new Button(this);
        b.setText(label);
        b.setTextSize(13);
        b.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);
        b.setTextColor(Color.parseColor("#9CA3AF"));
        b.setBackground(roundBg(Color.parseColor("#374151"), 24));
        b.setEnabled(false);
        b.setAlpha(0.55f);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, dp(48));
        lp.leftMargin = dp(6); lp.rightMargin = dp(6);
        b.setLayoutParams(lp);
        return b;
    }

    protected void endCallPlaceholder() {
        if (callDialog != null) { callDialog.dismiss(); callDialog = null; }
        addSystemMsg(callInvitees.isEmpty()
                ? "通话预览已关闭（功能开发中，未发起通话）"
                : "多人视频聊天预览已关闭（功能开发中，未邀请 "
                        + String.join("、", callInvitees) + "）");
        callInvitees.clear();
    }
}
