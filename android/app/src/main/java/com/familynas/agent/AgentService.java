package com.familynas.agent;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.os.Build;
import android.os.IBinder;

import java.io.File;
import java.io.IOException;

public class AgentService extends Service {
    public static final String ACTION_START = "com.familynas.agent.START";
    public static final String ACTION_STOP = "com.familynas.agent.STOP";
    private static final String CHANNEL_ID = "agent";
    private static Process process;
    private static volatile String lastError = "";
    private static volatile boolean stopping;

    public static boolean isRunning() {
        return process != null && process.isAlive();
    }

    /** 最近一次启动失败原因（界面展示用），成功启动后清空。 */
    public static String lastError() {
        return lastError;
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        if (intent != null && ACTION_STOP.equals(intent.getAction())) {
            stopAgent();
            stopForeground(STOP_FOREGROUND_REMOVE);
            stopSelf();
            return START_NOT_STICKY;
        }
        startForegroundWithNotification();
        startAgent();
        return START_STICKY;
    }

    private void startForegroundWithNotification() {
        NotificationManager nm = getSystemService(NotificationManager.class);
        if (nm != null && nm.getNotificationChannel(CHANNEL_ID) == null) {
            nm.createNotificationChannel(new NotificationChannel(
                    CHANNEL_ID, "家庭 NAS 助手", NotificationManager.IMPORTANCE_LOW));
        }
        Intent open = new Intent(this, MainActivity.class);
        PendingIntent pi = PendingIntent.getActivity(this, 0, open,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);
        Notification n = new Notification.Builder(this, CHANNEL_ID)
                .setContentTitle("家庭 NAS 助手运行中")
                .setContentText("保持运行，客服才能远程检测。点此打开界面。")
                .setSmallIcon(android.R.drawable.stat_sys_upload_done)
                .setContentIntent(pi)
                .setOngoing(true)
                .build();
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(1, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
        } else {
            startForeground(1, n);
        }
    }

    private void startAgent() {
        if (isRunning()) return;
        stopping = false;
        lastError = "";
        File bin = new File(getApplicationInfo().nativeLibraryDir, "libnasagent.so");
        if (!bin.exists()) {
            // 常见原因：APK 里没有本机 CPU 架构的 agent（如 x86_64 模拟器装了只有 arm64 的包）
            lastError = "缺少本机架构的 agent 组件（"
                    + android.os.Build.SUPPORTED_ABIS[0] + "），请安装完整版 APK";
            return;
        }
        File state = new File(getFilesDir(), "agent-state");
        //noinspection ResultOfMethodCallIgnored
        state.mkdirs();
        try {
            bin.setExecutable(true, false);
            ProcessBuilder pb = new ProcessBuilder(bin.getAbsolutePath(),
                    "-state", state.getAbsolutePath(), "-uiport", "18090");
            pb.directory(getFilesDir());
            pb.environment().put("HOME", getFilesDir().getAbsolutePath());
            pb.redirectErrorStream(true);
            pb.redirectOutput(new File(getFilesDir(), "agent.log"));
            process = pb.start();
            final Process p = process;
            // 进程秒退（如架构不匹配 exec format error）时记录原因，界面据此报错而不是一直“正在启动”
            new Thread(() -> {
                try {
                    int code = p.waitFor();
                    if (process == p) {
                        process = null;
                        if (!stopping && lastError.isEmpty()) {
                            String tail = logTail();
                            lastError = "agent 已退出（代码 " + code + "）"
                                    + (tail.isEmpty() ? "，可能是架构不匹配或组件损坏，请重装完整版 APK"
                                                      : "：" + tail);
                        }
                    }
                } catch (InterruptedException ignored) {
                }
            }).start();
        } catch (IOException e) {
            process = null;
            lastError = "agent 启动失败：" + e.getMessage()
                    + "（本机架构 " + android.os.Build.SUPPORTED_ABIS[0] + "）";
        }
    }

    /** agent.log 最后几行（退出原因），供界面显示真错误而不是猜。 */
    private String logTail() {
        try {
            java.io.File f = new java.io.File(getFilesDir(), "agent.log");
            if (!f.exists() || f.length() == 0) return "";
            byte[] buf = new byte[(int) Math.min(f.length(), 2048)];
            try (java.io.RandomAccessFile raf = new java.io.RandomAccessFile(f, "r")) {
                raf.seek(f.length() - buf.length);
                raf.readFully(buf);
            }
            String[] lines = new String(buf, java.nio.charset.StandardCharsets.UTF_8)
                    .trim().split("\n");
            return lines[lines.length - 1].trim();
        } catch (Exception e) {
            return "";
        }
    }

    private void stopAgent() {
        stopping = true;
        if (process != null) {
            process.destroy();
            process = null;
        }
    }

    @Override
    public void onDestroy() {
        stopAgent();
        super.onDestroy();
    }
}
