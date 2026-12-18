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

    public static boolean isRunning() {
        return process != null && process.isAlive();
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
        File bin = new File(getApplicationInfo().nativeLibraryDir, "libnasagent.so");
        if (!bin.exists()) return; // 界面会提示缺少 agent 组件
        File state = new File(getFilesDir(), "agent-state");
        //noinspection ResultOfMethodCallIgnored
        state.mkdirs();
        try {
            ProcessBuilder pb = new ProcessBuilder(bin.getAbsolutePath(),
                    "-state", state.getAbsolutePath());
            pb.directory(getFilesDir());
            pb.environment().put("HOME", getFilesDir().getAbsolutePath());
            pb.redirectErrorStream(true);
            pb.redirectOutput(new File(getFilesDir(), "agent.log"));
            process = pb.start();
        } catch (IOException ignored) {
        }
    }

    private void stopAgent() {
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
