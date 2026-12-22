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
/** 模块：MediaModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class MediaModule extends AppBase {
    protected void startRecording() {
        if (recording || !polling || destroyed) return;
        if (checkSelfPermission(Manifest.permission.RECORD_AUDIO)
                != PackageManager.PERMISSION_GRANTED) {
            requestPermissions(new String[]{Manifest.permission.RECORD_AUDIO},
                    REQ_RECORD_AUDIO);
            Toast.makeText(this, "请允许录音权限后，再长按录音", Toast.LENGTH_LONG).show();
            return;
        }
        try {
            File dir = new File(getCacheDir(), "voice");
            if (!dir.exists()) dir.mkdirs();
            recordFile = new File(dir, "voice_" + System.currentTimeMillis() + ".m4a");
            recorder = new MediaRecorder();
            recorder.setAudioSource(MediaRecorder.AudioSource.MIC);
            recorder.setOutputFormat(MediaRecorder.OutputFormat.MPEG_4);
            recorder.setAudioEncoder(MediaRecorder.AudioEncoder.AAC);
            recorder.setAudioSamplingRate(16000);
            recorder.setAudioEncodingBitRate(32000);
            recorder.setAudioChannels(1);
            recorder.setOutputFile(recordFile.getAbsolutePath());
            recorder.prepare();
            recorder.start();
            recording = true;
            recordCancelled = false;
            recordStartMs = System.currentTimeMillis();
            msgInput.setBackground(roundBg(Color.parseColor("#FDE8E8"), RADIUS_INPUT));
            updateRecordingHint();
            handler.postDelayed(this::tickRecording, 500);
        } catch (Exception e) {
            releaseRecorder();
            if (recordFile != null) {
                //noinspection ResultOfMethodCallIgnored
                recordFile.delete();
                recordFile = null;
            }
            Toast.makeText(this, "录音启动失败，请检查麦克风权限", Toast.LENGTH_SHORT).show();
        }
    }

    protected void tickRecording() {
        if (!recording) return;
        updateRecordingHint();
        handler.postDelayed(this::tickRecording, 500);
    }

    protected void updateRecordingHint() {
        long sec = Math.max(0, (System.currentTimeMillis() - recordStartMs) / 1000);
        msgInput.setHint(recordCancelled
                ? "松开取消录音"
                : "正在录音 " + sec + "″…松开发送，上滑取消");
    }

    protected void finishRecording(boolean cancel) {
        if (!recording) return;
        recording = false;
        long sec = Math.max(0, Math.round(
                (System.currentTimeMillis() - recordStartMs) / 1000f));
        boolean stopped = false;
        if (recorder != null) {
            try { recorder.stop(); stopped = true; } catch (Exception ignored) { }
        }
        releaseRecorder();
        if (msgInput != null) {
            msgInput.setBackground(roundBg(cPill, RADIUS_INPUT));
            msgInput.setHint("消息（长按说话 🎤）");
        }
        File f = recordFile;
        recordFile = null;
        if (cancel) {
            if (f != null) f.delete();
            Toast.makeText(this, "已取消录音", Toast.LENGTH_SHORT).show();
            return;
        }
        if (!stopped || sec < 1 || f == null || !f.exists() || f.length() == 0) {
            if (f != null) f.delete();
            Toast.makeText(this, "录音太短，长按久一点再松开", Toast.LENGTH_SHORT).show();
            return;
        }
        String label = "🎤 语音消息 " + sec + "″";
        ChatEntry e = newMediaEntry(label + "（点击播放）", label, "voice",
                f.getName(), () -> playVoice(f));
        if (serverBase().isEmpty()) {
            e.state = "local";
            if (e.statusView != null) e.statusView.setText("未连接，仅本机预览");
            persistChatCache();
        } else {
            uploadMedia(e, "voice", f.getName(), f.length(), "audio/mp4",
                    (int) sec, () -> new FileInputStream(f));
        }
    }

    protected void releaseRecorder() {
        if (recorder != null) {
            try { recorder.reset(); } catch (Exception ignored) { }
            try { recorder.release(); } catch (Exception ignored) { }
            recorder = null;
        }
    }

    protected void playVoice(File f) {
        try {
            if (player != null) {
                try { player.stop(); } catch (Exception ignored) { }
                player.release();
                player = null;
                return;
            }
            player = new MediaPlayer();
            player.setDataSource(f.getAbsolutePath());
            player.setOnCompletionListener(mp -> {
                mp.release();
                if (player == mp) player = null;
            });
            player.setOnErrorListener((mp, what, extra) -> {
                mp.release();
                if (player == mp) player = null;
                Toast.makeText(this, "语音播放失败", Toast.LENGTH_SHORT).show();
                return true;
            });
            player.prepare();
            player.start();
            Toast.makeText(this, "正在播放，再点一次停止", Toast.LENGTH_SHORT).show();
        } catch (Exception e) {
            if (player != null) { player.release(); player = null; }
            Toast.makeText(this, "语音播放失败", Toast.LENGTH_SHORT).show();
        }
    }


    // ---------- 媒体发送（图片/文件/语音）与通话入口 ----------

    protected interface StreamSupplier { InputStream open() throws Exception; }

    protected void showAttachMenu() {
        new AlertDialog.Builder(this).setTitle("发送")
                .setItems(new String[]{"🖼 发送图片", "📎 发送文件",
                        "📞 语音通话", "📹 视频通话"}, (d, which) -> {
                    if (which == 0) pickMedia(true);
                    else if (which == 1) pickMedia(false);
                    else startCall(which == 3);
                }).show();
    }

    protected void pickMedia(boolean image) {
        Intent i = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        i.addCategory(Intent.CATEGORY_OPENABLE);
        i.setType(image ? "image/*" : "*/*");
        try {
            startActivityForResult(i, image ? REQ_PICK_IMAGE : REQ_PICK_FILE);
        } catch (Exception e) {
            showFailureHelp("选择文件", "打不开文件选择器。",
                    () -> pickMedia(image));
        }
    }

    @Override
    protected void onActivityResult(int req, int result, Intent data) {
        super.onActivityResult(req, result, data);
        if (result != RESULT_OK || data == null || data.getData() == null) return;
        if (req != REQ_PICK_IMAGE && req != REQ_PICK_FILE) return;
        Uri uri = data.getData();
        String name = "file", mime = getContentResolver().getType(uri);
        long size = -1;
        try (Cursor c = getContentResolver().query(uri,
                new String[]{OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE},
                null, null, null)) {
            if (c != null && c.moveToFirst()) {
                name = c.getString(0);
                if (!c.isNull(1)) size = c.getLong(1);
            }
        } catch (Exception ignored) { }
        if (name == null || name.isEmpty()) name = "file";
        if (!name.contains(".")) {
            if (req == REQ_PICK_IMAGE) {
                if ("image/png".equals(mime)) name += ".png";
                else if ("image/webp".equals(mime)) name += ".webp";
                else if ("image/gif".equals(mime)) name += ".gif";
                else name += ".jpg";
            } else if (mime != null) {
                String ext = android.webkit.MimeTypeMap.getSingleton()
                        .getExtensionFromMimeType(mime);
                if (ext != null && !ext.isEmpty()) name += "." + ext;
            }
        }
        if (size > MAX_MEDIA_BYTES) {
            Toast.makeText(this, "文件太大（最多100MB）", Toast.LENGTH_LONG).show();
            return;
        }
        String kind = req == REQ_PICK_IMAGE ? "image"
                : (mime != null && mime.startsWith("video/") ? "video" : "file");
        String icon = "image".equals(kind) ? "🖼 图片 " : "video".equals(kind)
                ? "🎬 视频 " : "📎 文件 ";
        String label = icon + name;
        final String fname = name;
        Runnable click = "image".equals(kind) ? () -> previewImage(uri) : null;
        ChatEntry e = newMediaEntry(label, label, kind, fname, click);
        if (serverBase().isEmpty()) {
            e.state = "local";
            if (e.statusView != null) e.statusView.setText("未连接，仅本机预览");
            persistChatCache();
            return;
        }
        uploadMedia(e, kind, fname, size,
                mime == null ? "application/octet-stream" : mime,
                0, () -> getContentResolver().openInputStream(uri));
    }

    /** 建一条自己发的媒体条目并渲染（显示文本与服务端 label 可不同）。 */
    protected ChatEntry newMediaEntry(String display, String serverLabel,
                                      String kind, String mediaName,
                                      Runnable onBubbleClick) {
        ChatEntry e = new ChatEntry();
        e.localId = java.util.UUID.randomUUID().toString();
        e.clientMsgId = e.localId; // 幂等 id 与本机条目同生，重发不换
        e.from = mySenderName();
        e.text = display;
        e.serverText = serverLabel;
        e.kind = kind;
        e.mediaName = mediaName == null ? "" : mediaName;
        e.unixMs = System.currentTimeMillis();
        e.mine = true;
        e.state = "local";
        chatEntries.add(e);
        renderEntry(e, onBubbleClick);
        trimChatEntries();
        return e;
    }

    /**
     * 上传媒体，带 client_msg_id 幂等键（查询参数，重发复用同一值；
     * 服务端需按它去重并回显，见 ChatModule.doSend 说明）。
     * 响应带 message.id/media_id 则对账标记已发送；失败保留条目可点
     * 重发，并轮询一次对账响应丢失但服务端已收到的情况。
     */
    protected void uploadMedia(ChatEntry e, String kind, String name, long size,
                               String mime, int durationSec,
                               StreamSupplier supplier) {
        if ("sending".equals(e.state) || "sent".equals(e.state)) return;
        String base = serverBase();
        if (base.isEmpty()) {
            e.state = "local";
            if (e.statusView != null) e.statusView.setText("未连接，仅本机预览");
            persistChatCache();
            return;
        }
        ensureClientMsgId(e); // 旧缓存条目补齐；已有则复用，重发不换 id
        e.state = "sending";
        if (e.statusView != null) {
            e.statusView.setText("上传中…");
            e.statusView.setTextColor(cSub);
            e.statusView.setOnClickListener(null);
        }
        persistChatCache();
        ioExecute(() -> {
            long serverId = -1;
            String serverMediaId = "";
            HttpURLConnection c = null;
            try {
                String url = base + "/api/media?kind=" + kind
                        + "&duration_sec=" + durationSec + "&from="
                        + URLEncoder.encode(mySenderName(), "UTF-8")
                        + "&client_msg_id="
                        + URLEncoder.encode(ensureClientMsgId(e), "UTF-8");
                c = openConn(url);
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(120000);
                c.setRequestProperty("Content-Type", mime);
                c.setRequestProperty("X-File-Name",
                        URLEncoder.encode(name, "UTF-8").replace("+", "%20"));
                authHeaders(c);
                if (size > 0) c.setFixedLengthStreamingMode(size);
                else c.setChunkedStreamingMode(8192);
                long sent = 0; int lastPct = -1;
                InputStream rawIn = supplier.open();
                if (rawIn == null) throw new java.io.IOException("no input");
                try (InputStream in = rawIn;
                     OutputStream out = c.getOutputStream()) {
                    byte[] buf = new byte[8192]; int n;
                    while ((n = in.read(buf)) > 0) {
                        out.write(buf, 0, n);
                        sent += n;
                        if (size > 0 && e.statusView != null) {
                            int pct = (int) (sent * 100 / size);
                            if (pct != lastPct) {
                                lastPct = pct;
                                handler.post(() -> {
                                    if ("sending".equals(e.state)) {
                                        e.statusView.setText("上传中 " + pct + "%");
                                    }
                                });
                            }
                        }
                    }
                }
                int code = c.getResponseCode();
                InputStream respIn = code >= 200 && code < 300
                        ? c.getInputStream() : c.getErrorStream();
                String resp = respIn == null ? ""
                        : new String(readAllBytesCompat(respIn), StandardCharsets.UTF_8);
                if (code >= 200 && code < 300) {
                    serverId = 0;
                    try {
                        JSONObject msg = new JSONObject(resp).optJSONObject("message");
                        if (msg != null) {
                            serverId = msg.optLong("id");
                            serverMediaId = msg.optString("media_id");
                            e.memberId = memberIdOf(msg);
                            learnMyMemberId(e.memberId);
                        }
                    } catch (Exception ignored) {
                    }
                } else {
                    serverId = -code; // 负值编码状态码，-1=连接层失败
                }
            } catch (Exception ignored) {
            } finally {
                if (c != null) c.disconnect();
            }
            final long sid = serverId;
            final String smid = serverMediaId;
            handler.post(() -> {
                if (!chatEntries.contains(e) || !isKnownServerBase(base)) return;
                if (sid >= 0) {
                    if (sid > 0) {
                        e.id = sid;
                        seenMsgIds.add(sid);
                        if (!smid.isEmpty()) e.mediaId = smid;
                        e.state = "sent";
                    }
                    // sid==0：旧服务端没回 id，保持 sending 靠轮询 label 对账
                    if (e.statusView != null) e.statusView.setText("已发送");
                    setChatConn(true, "已连接家庭服务器");
                    persistChatCache();
                    pollMessages();
                } else {
                    e.state = "failed";
                    int failCode = sid < -1 ? (int) -sid : -1;
                    setChatConn(false, connErrorLabel(failCode));
                    if (e.statusView != null) {
                        e.statusView.setText(failCode == 401 || failCode == 403
                                ? "上传失败：没通过验证，重新加入家庭后点这里重发"
                                : "上传失败，点这里重发");
                        e.statusView.setTextColor(cDanger);
                        e.statusView.setOnClickListener(v -> uploadMedia(
                                e, kind, name, size, mime, durationSec, supplier));
                    }
                    persistChatCache();
                    pollMessages(); // 响应可能丢了但服务端已收到，先对账
                }
            });
        });
    }

    protected void previewImage(Uri uri) {
        ioExecute(() -> {
            try {
                BitmapFactory.Options opts = new BitmapFactory.Options();
                opts.inJustDecodeBounds = true;
                try (InputStream in = getContentResolver().openInputStream(uri)) {
                    if (in == null) throw new java.io.IOException("no input");
                    BitmapFactory.decodeStream(in, null, opts);
                }
                int sample = 1;
                while (opts.outWidth / sample > 2048
                        || opts.outHeight / sample > 2048) {
                    sample *= 2;
                }
                opts.inJustDecodeBounds = false;
                opts.inSampleSize = sample;
                android.graphics.Bitmap bmp;
                try (InputStream in = getContentResolver().openInputStream(uri)) {
                    if (in == null) throw new java.io.IOException("no input");
                    bmp = BitmapFactory.decodeStream(in, null, opts);
                }
                if (bmp == null) throw new java.io.IOException("bad image");
                handler.post(() -> {
                    ImageView iv = new ImageView(this);
                    iv.setImageBitmap(bmp);
                    iv.setAdjustViewBounds(true);
                    new AlertDialog.Builder(this).setView(iv)
                            .setPositiveButton("关闭", null).show();
                });
            } catch (Exception e) {
                handler.post(() -> Toast.makeText(this,
                        "图片打不开", Toast.LENGTH_SHORT).show());
            }
        });
    }

    /** 点击家人发的媒体：下载到缓存后播放/预览。 */
    protected void openRemoteMedia(String mediaId, String kind, String mediaName) {
        String base = serverBase();
        if (base.isEmpty()) return;
        Toast.makeText(this, "正在下载…", Toast.LENGTH_SHORT).show();
        ioExecute(() -> {
            HttpURLConnection c = null;
            try {
                c = openConn(base + "/api/media/"
                        + URLEncoder.encode(mediaId, "UTF-8"));
                c.setConnectTimeout(5000); c.setReadTimeout(120000);
                authHeaders(c);
                if (c.getResponseCode() != 200) throw new Exception("http");
                File dir = new File(getCacheDir(), "media");
                if (!dir.exists()) dir.mkdirs();
                String safe = mediaName == null || mediaName.isEmpty()
                        ? mediaId : mediaName.replaceAll("[\\\\/:*?\"<>|]", "_");
                String prefix = mediaId.length() >= 8 ? mediaId.substring(0, 8) : mediaId;
                File f = new File(dir, prefix + "_" + safe);
                try (InputStream in = c.getInputStream();
                     OutputStream out = new FileOutputStream(f)) {
                    byte[] buf = new byte[8192]; int n;
                    while ((n = in.read(buf)) > 0) out.write(buf, 0, n);
                }
                trimCacheDir(dir, 100L * 1024 * 1024, f);
                trimCacheDir(new File(getCacheDir(), "voice"), 30L * 1024 * 1024, null);
                handler.post(() -> {
                    if ("voice".equals(kind)) playVoice(f);
                    else if ("image".equals(kind)) {
                        BitmapFactory.Options opts = new BitmapFactory.Options();
                        opts.inJustDecodeBounds = true;
                        BitmapFactory.decodeFile(f.getAbsolutePath(), opts);
                        int sample = 1;
                        while (opts.outWidth / sample > 2048 || opts.outHeight / sample > 2048) {
                            sample *= 2;
                        }
                        opts.inJustDecodeBounds = false;
                        opts.inSampleSize = sample;
                        android.graphics.Bitmap bmp = BitmapFactory.decodeFile(
                                f.getAbsolutePath(), opts);
                        if (bmp == null) {
                            Toast.makeText(this, "图片无法打开（格式不支持或已损坏）",
                                    Toast.LENGTH_SHORT).show();
                            return;
                        }
                        ImageView iv = new ImageView(this);
                        iv.setImageBitmap(bmp);
                        iv.setAdjustViewBounds(true);
                        new AlertDialog.Builder(this).setView(iv)
                                .setPositiveButton("关闭", null).show();
                    } else {
                        openSharedFile(f);
                    }
                });
            } catch (Exception e) {
                handler.post(() -> Toast.makeText(this,
                        "下载失败，请确认小主机在线", Toast.LENGTH_SHORT).show());
            } finally {
                if (c != null) c.disconnect();
            }
        });
    }

    /**
     * 用 ShareProvider 的 content:// URI 打开/分享本机文件（替代 Uri.fromFile，
     * targetSdk 34 下后者跨应用会抛 FileUriExposedException）。
     */
    protected void openSharedFile(File f) {
        Uri uri = ShareProvider.uriForFile(this, f);
        if (uri == null) {
            Toast.makeText(this, "已下载到本机缓存：" + f.getName(),
                    Toast.LENGTH_LONG).show();
            return;
        }
        String mime = getContentResolver().getType(uri);
        try {
            Intent i = new Intent(Intent.ACTION_VIEW);
            i.setDataAndType(uri,
                    mime == null ? "application/octet-stream" : mime);
            i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
            startActivity(i);
        } catch (Exception e) {
            Toast.makeText(this, "没有能打开这个文件的应用，文件在应用缓存里",
                    Toast.LENGTH_LONG).show();
        }
    }

    /** 分享本机文件到其他应用（微信/文件管理等），走 content:// 授权。 */
    protected void shareFile(Uri uri, String name) {
        if (uri == null) return;
        try {
            String mime = getContentResolver().getType(uri);
            Intent i = new Intent(Intent.ACTION_SEND);
            i.setType(mime == null ? "application/octet-stream" : mime);
            i.putExtra(Intent.EXTRA_STREAM, uri);
            i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
            startActivity(Intent.createChooser(i, "分享 " + name));
        } catch (Exception e) {
            Toast.makeText(this, "没有能分享这个文件的应用",
                    Toast.LENGTH_LONG).show();
        }
    }

    /** 缓存目录按修改时间从旧到新淘汰，控制总大小上限（保护 keep 文件不误删）。 */
    private void trimCacheDir(File dir, long maxBytes, File keep) {
        if (dir == null || !dir.isDirectory()) return;
        File[] files = dir.listFiles();
        if (files == null || files.length == 0) return;
        long total = 0;
        for (File f : files) {
            if (f.isFile()) total += f.length();
        }
        if (total <= maxBytes) return;
        java.util.Arrays.sort(files, (a, b) -> Long.compare(a.lastModified(), b.lastModified()));
        String keepPath = keep == null ? "" : keep.getAbsolutePath();
        for (File f : files) {
            if (total <= maxBytes) break;
            if (!f.isFile() || f.getAbsolutePath().equals(keepPath)) continue;
            long len = f.length();
            if (f.delete()) total -= len;
        }
    }

}
