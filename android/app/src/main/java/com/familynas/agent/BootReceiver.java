package com.familynas.agent;

import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;

/**
 * 开机 / 应用升级后恢复本机组网服务：仅当用户此前已启动过且未主动
 * 停止（agent_was_running）才拉起，从未启动/已停止的不自启打扰。
 * 部分系统版本限制开机广播拉起 dataSync 前台服务，失败时静默，
 * 用户打开 App 时 MainActivity 会再尝试恢复。
 */
public class BootReceiver extends BroadcastReceiver {
    @Override
    public void onReceive(Context context, Intent intent) {
        String action = intent == null ? "" : intent.getAction();
        if (Intent.ACTION_BOOT_COMPLETED.equals(action)
                || Intent.ACTION_MY_PACKAGE_REPLACED.equals(action)) {
            AgentService.restoreIfWasRunning(context);
        }
    }
}
