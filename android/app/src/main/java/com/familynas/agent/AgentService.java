package com.familynas.agent;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.app.Service;
import android.content.Context;
import android.content.Intent;
import android.content.pm.ServiceInfo;
import android.os.Build;
import android.os.IBinder;

import java.io.File;
import java.io.FileInputStream;
import java.io.FileOutputStream;
import java.io.IOException;
import java.nio.charset.StandardCharsets;

/**
 * 本机 agent（jniLibs 里的 libnasagent.so）的前台服务。
 *
 * 状态一致性约定（通知不许假装 running）：
 * - 启动失败（缺组件/exec 失败）：通知改成失败原因、撤前台、停服务；
 * - agent 进程意外退出：通知改成已退出+原因、撤前台、停服务；
 * - 用户主动停止：撤通知、停服务。
 *
 * App 进程被杀后服务 START_STICKY 重启时，旧 agent 子进程可能还活着：
 * 启动时先按 pid 文件接管存活的旧进程（校验 /proc/<pid>/cmdline），
 * 不再重复拉起第二个 agent 抢端口；接管的进程用轮询线程监视其退出。
 */
public class AgentService extends Service {
    public static final String ACTION_START = "com.familynas.agent.START";
    public static final String ACTION_STOP = "com.familynas.agent.STOP";
    private static final String CHANNEL_ID = "agent";
    private static final int NOTIFICATION_ID = 1;
    // 自启恢复标记：用户启动过组网服务且未主动停止时为 true。
    // 开机/升级广播与打开 App 时据此恢复；主动停止或组件缺失时清除。
    static final String PREFS = "family_nas";
    static final String KEY_WAS_RUNNING = "agent_was_running";

    static void setWasRunning(Context ctx, boolean v) {
        try {
            ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
                    .edit().putBoolean(KEY_WAS_RUNNING, v).apply();
        } catch (Exception ignored) { }
    }

    static boolean wasRunning(Context ctx) {
        try {
            return ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
                    .getBoolean(KEY_WAS_RUNNING, false);
        } catch (Exception e) {
            return false;
        }
    }

    /**
     * 此前在运行但现在没跑时尝试恢复（开机广播 / 打开 App 调用）。
     * 返回是否已发起启动。系统限制前台服务后台启动时（如部分机型
     * 开机广播不允许拉起 dataSync 前台服务）捕获异常不崩溃，
     * 用户打开 App 时 onCreate 还会再试一次。
     */
    public static boolean restoreIfWasRunning(Context ctx) {
        if (isRunning() || !wasRunning(ctx)) return false;
        if (!new File(ctx.getApplicationInfo().nativeLibraryDir,
                "libnasagent.so").exists()) {
            setWasRunning(ctx, false);
            lastError = "缺少本机架构的 agent 组件，请安装完整版 APK";
            return false;
        }
        try {
            Intent i = new Intent(ctx, AgentService.class);
            i.setAction(ACTION_START);
            if (Build.VERSION.SDK_INT >= 26) {
                ctx.startForegroundService(i);
            } else {
                ctx.startService(i);
            }
            return true;
        } catch (Exception e) {
            lastError = "组网服务自动恢复失败，请打开应用手动启动";
            return false;
        }
    }

    private static volatile Process process;
    private static volatile int adoptedPid;
    private static volatile String lastError = "";
    private static volatile boolean stopping;

    public static boolean isRunning() {
        Process p = process;
        if (p != null && p.isAlive()) return true;
        int pid = adoptedPid;
        return pid > 0 && pidAlive(pid);
    }

    /** 最近一次启动失败/退出原因（界面展示用），成功启动后清空。 */
    public static String lastError() {
        return lastError;
    }

    private static String firstAbi() {
        String[] abis = Build.SUPPORTED_ABIS;
        return abis != null && abis.length > 0 ? abis[0] : "unknown";
    }

    @Override
    public IBinder onBind(Intent intent) {
        return null;
    }

    @Override
    public int onStartCommand(Intent intent, int flags, int startId) {
        if (intent != null && ACTION_STOP.equals(intent.getAction())) {
            stopping = true;
            setWasRunning(this, false); // 用户主动停止：开机/App 打开不再自启
            stopAgent();
            stopForeground(STOP_FOREGROUND_REMOVE);
            stopSelf();
            return START_NOT_STICKY;
        }
        // 先进前台（系统要求 startForegroundService 后尽快调用），
        // 启动结果出来后立刻按真实状态刷新/撤销通知
        startForegroundWithNotification(buildNotification(
                "家庭 NAS 助手运行中",
                "保持运行，客服才能远程检测。点此打开界面。", true));
        if (!startAgent()) {
            // 启动即失败（如缺组件）：清自启标记，避免每次开机反复失败；
            // 运行中意外退出走 watcher 的 failAndStop，标记保留待恢复
            setWasRunning(this, false);
            failAndStop();
            return START_NOT_STICKY;
        }
        setWasRunning(this, true);
        return START_STICKY;
    }

    private Notification buildNotification(String title, String text,
                                           boolean ongoing) {
        NotificationManager nm = getSystemService(NotificationManager.class);
        if (nm != null && nm.getNotificationChannel(CHANNEL_ID) == null) {
            nm.createNotificationChannel(new NotificationChannel(
                    CHANNEL_ID, "家庭 NAS 助手", NotificationManager.IMPORTANCE_LOW));
        }
        Intent open = new Intent(this, MainActivity.class);
        PendingIntent pi = PendingIntent.getActivity(this, 0, open,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);
        return new Notification.Builder(this, CHANNEL_ID)
                .setContentTitle(title)
                .setContentText(text)
                .setStyle(new Notification.BigTextStyle().bigText(text))
                .setSmallIcon(android.R.drawable.stat_sys_upload_done)
                .setContentIntent(pi)
                .setOngoing(ongoing)
                .setAutoCancel(!ongoing)
                .build();
    }

    private void startForegroundWithNotification(Notification n) {
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(NOTIFICATION_ID, n,
                    ServiceInfo.FOREGROUND_SERVICE_TYPE_DATA_SYNC);
        } else {
            startForeground(NOTIFICATION_ID, n);
        }
    }

    /**
     * agent 没跑起来/已退出：通知改成真实状态（可划掉），撤前台并停服务，
     * 不留一个写着“运行中”的假通知和空转的前台服务。
     */
    private void failAndStop() {
        String err = lastError;
        Notification n = buildNotification(
                "家庭 NAS 助手已停止",
                err.isEmpty() ? "本机组网服务未运行，点此打开界面重新启动。"
                        : err + "。点此打开界面处理。",
                false);
        NotificationManager nm = getSystemService(NotificationManager.class);
        if (nm != null) nm.notify(NOTIFICATION_ID, n);
        stopForeground(STOP_FOREGROUND_DETACH);
        stopSelf();
    }

    /** 返回 agent 是否在运行（新拉起或接管旧进程）。 */
    private synchronized boolean startAgent() {
        if (isRunning()) {
            lastError = "";
            return true;
        }
        process = null;
        adoptedPid = 0;
        stopping = false;
        lastError = "";

        // 接管 App 进程重启前还活着的旧 agent，避免双开抢 18090/18091 端口
        int oldPid = readPidFile();
        if (oldPid > 0 && pidAlive(oldPid)) {
            adoptedPid = oldPid;
            watchAdopted(oldPid);
            return true;
        }

        File bin = new File(getApplicationInfo().nativeLibraryDir, "libnasagent.so");
        if (!bin.exists()) {
            // 常见原因：APK 里没有本机 CPU 架构的 agent（如 x86_64 模拟器装了只有 arm64 的包）
            lastError = "缺少本机架构的 agent 组件（"
                    + firstAbi() + "），请安装完整版 APK";
            return false;
        }
        File state = new File(getFilesDir(), "agent-state");
        //noinspection ResultOfMethodCallIgnored
        state.mkdirs();
        try {
            //noinspection ResultOfMethodCallIgnored
            bin.setExecutable(true, false);
            ProcessBuilder pb = new ProcessBuilder(bin.getAbsolutePath(),
                    "-state", state.getAbsolutePath(), "-uiport", "18090");
            pb.directory(getFilesDir());
            pb.environment().put("HOME", getFilesDir().getAbsolutePath());
            pb.redirectErrorStream(true);
            File logFile = new File(getFilesDir(), "agent.log");
            if (logFile.exists() && logFile.length() > 5L * 1024 * 1024) {
                File prev = new File(getFilesDir(), "agent.log.1");
                //noinspection ResultOfMethodCallIgnored
                if (prev.exists()) prev.delete();
                //noinspection ResultOfMethodCallIgnored
                logFile.renameTo(prev);
            }
            pb.redirectOutput(logFile);
            Process p = pb.start();
            process = p;
            writePidFile(processPid(p));
            // 进程秒退（如架构不匹配 exec format error）时记录原因并同步通知，
            // 界面/通知据此报错而不是一直“正在启动/运行中”
            new Thread(() -> {
                try {
                    int code = p.waitFor();
                    boolean unexpected;
                    synchronized (AgentService.this) {
                        unexpected = process == p && !stopping;
                        if (process == p) {
                            process = null;
                            clearPidFile(processPid(p));
                        }
                    }
                    if (unexpected) {
                        String tail = logTail();
                        lastError = "agent 已退出（代码 " + code + "）"
                                + (tail.isEmpty()
                                        ? "，可能是架构不匹配或组件损坏，请重装完整版 APK"
                                        : "：" + tail);
                        failAndStop();
                    }
                } catch (InterruptedException ignored) {
                }
            }, "agent-watcher").start();
            return true;
        } catch (IOException e) {
            process = null;
            lastError = "agent 启动失败：" + e.getMessage()
                    + "（本机架构 " + firstAbi() + "）";
            return false;
        }
    }

    /** 接管的进程没有 waitFor，轮询 /proc 监视退出并同步通知。 */
    private void watchAdopted(final int pid) {
        new Thread(() -> {
            while (!stopping && adoptedPid == pid && pidAlive(pid)) {
                try {
                    Thread.sleep(5000);
                } catch (InterruptedException e) {
                    return;
                }
            }
            boolean unexpected;
            synchronized (AgentService.this) {
                unexpected = adoptedPid == pid && !stopping;
                if (adoptedPid == pid) {
                    adoptedPid = 0;
                    clearPidFile(pid);
                }
            }
            if (unexpected) {
                String tail = logTail();
                lastError = "agent 已退出"
                        + (tail.isEmpty() ? "" : "：" + tail);
                failAndStop();
            }
        }, "agent-adopted-watcher").start();
    }

    /** Android 的 Process 没有 pid()（Java 9 API），反射读内部 pid 字段。 */
    private static int processPid(Process p) {
        try {
            java.lang.reflect.Field f = p.getClass().getDeclaredField("pid");
            f.setAccessible(true);
            return f.getInt(p);
        } catch (Exception e) {
            return 0;
        }
    }

    private File pidFile() {
        return new File(getFilesDir(), "agent.pid");
    }

    private int readPidFile() {
        try (FileInputStream in = new FileInputStream(pidFile())) {
            byte[] buf = new byte[32];
            int n = in.read(buf);
            if (n <= 0) return 0;
            return Integer.parseInt(
                    new String(buf, 0, n, StandardCharsets.UTF_8).trim());
        } catch (Exception e) {
            return 0;
        }
    }

    private void writePidFile(int pid) {
        try (FileOutputStream out = new FileOutputStream(pidFile())) {
            out.write(String.valueOf(pid).getBytes(StandardCharsets.UTF_8));
        } catch (Exception ignored) {
        }
    }

    private void clearPidFile(int pid) {
        if (readPidFile() == pid) {
            //noinspection ResultOfMethodCallIgnored
            pidFile().delete();
        }
    }

    /** pid 存活且确实是本应用的 agent（防 pid 被系统复用给别的进程）。 */
    private static boolean pidAlive(int pid) {
        if (pid <= 0) return false;
        try (FileInputStream in = new FileInputStream("/proc/" + pid + "/cmdline")) {
            byte[] buf = new byte[512];
            int n = in.read(buf);
            if (n <= 0) return false;
            String cmd = new String(buf, 0, n, StandardCharsets.UTF_8);
            return cmd.contains("libnasagent.so");
        } catch (Exception e) {
            return false;
        }
    }

    /** agent.log 最后几行（退出原因），供界面/通知显示真错误而不是猜。 */
    private String logTail() {
        try {
            File f = new File(getFilesDir(), "agent.log");
            if (!f.exists() || f.length() == 0) return "";
            byte[] buf = new byte[(int) Math.min(f.length(), 2048)];
            try (java.io.RandomAccessFile raf =
                         new java.io.RandomAccessFile(f, "r")) {
                raf.seek(f.length() - buf.length);
                raf.readFully(buf);
            }
            String[] lines = new String(buf, StandardCharsets.UTF_8)
                    .trim().split("\n");
            return lines[lines.length - 1].trim();
        } catch (Exception e) {
            return "";
        }
    }

    private synchronized void stopAgent() {
        Process p = process;
        process = null;
        if (p != null) {
            clearPidFile(processPid(p));
            p.destroy();
        }
        int pid = adoptedPid;
        adoptedPid = 0;
        if (pid > 0) {
            clearPidFile(pid);
            // 接管的进程没有 Process 对象，同 uid 可直接发信号
            android.os.Process.killProcess(pid);
        }
    }

    @Override
    public void onDestroy() {
        stopping = true;
        stopAgent();
        super.onDestroy();
    }
}
