package com.familynas.agent;

import android.Manifest;
import android.app.Activity;
import android.app.AlertDialog;
import android.content.ClipData;
import android.database.Cursor;
import android.graphics.Bitmap;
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
/** 模块：FilesModule。由 MainActivity 拆分，继承链见 README 维护说明。 */
abstract class FilesModule extends FamilyModule {
    protected static final int REQ_UPLOAD_FILE = 6;
    protected static final long MAX_NAS_UPLOAD_BYTES = 2L * 1024 * 1024 * 1024;

    // 文件页状态：当前目录（相对小主机文件根目录，"" 为根目录）
    protected String filesPath = "";
    protected String filesParent = "";
    protected boolean filesLoading;
    protected boolean filesSearchMode;
    protected LinearLayout filesListView;
    protected LinearLayout filesRecentView;
    protected LinearLayout filesRecentCard;
    protected TextView filesPathView;
    protected TextView filesCapView;
    protected LinearLayout filesBarFill;
    protected Button filesBackBtn;
    protected EditText filesSearchInput;
    // 分类过滤：0 全部 / 1 照片 / 2 视频 / 3 文档 / 4 音乐 / 5 下载 / 6 备份
    // （本地过滤已拉列表，不重复请求；范围见 filesChipNote 说明）
    protected int filesFilter;
    protected final TextView[] filesChips = new TextView[7];
    protected TextView filesChipNote; // 分类范围说明（本文件夹内/本次搜索结果）
    protected org.json.JSONArray filesEntriesCache;
    protected boolean filesTruncated;
    protected String filesSearchQuery = "";

    /** 聊天页「看照片」：直达文件页并切到照片分类。 */
    @Override
    protected void openPhotos() {
        filesFilter = 1;
        styleFilesChips();
        showPage(2); // showPage 会 refreshFiles，按照片分类渲染
    }

    /** 聊天页「备份」：选一个文件存到小主机（复用文件页上传）。 */
    @Override
    protected void openBackup() {
        if (serverBase().isEmpty()) {
            showFailureHelp("备份", "还没连接小主机，先去设置连接后再备份。",
                    null);
            return;
        }
        pickUploadFile();
    }

    protected LinearLayout buildFilesPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(cBg);
        page.addView(pageTitle("文件"));

        ScrollView scroll = new ScrollView(this);
        scroll.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        LinearLayout body = new LinearLayout(this);
        body.setOrientation(LinearLayout.VERTICAL);
        body.setPadding(0, 0, 0, dp(24));
        scroll.addView(body);
        page.addView(scroll);

        // 存储容量卡
        LinearLayout storage = card();
        storage.addView(text("小主机存储", 18, cText, true));
        filesStorageView = text("未连接小主机", 15, cSub, false);
        filesStorageView.setPadding(0, dp(8), 0, 0);
        storage.addView(filesStorageView);
        LinearLayout barBg = new LinearLayout(this);
        barBg.setOrientation(LinearLayout.HORIZONTAL);
        barBg.setBackground(roundBg(cBg, 4));
        LinearLayout.LayoutParams blp = matchWrap(12);
        blp.height = dp(8);
        barBg.setLayoutParams(blp);
        filesBarFill = new LinearLayout(this);
        filesBarFill.setBackground(roundBg(GREEN, 4));
        filesBarFill.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.MATCH_PARENT, 0f));
        barBg.addView(filesBarFill);
        View barRest = new View(this);
        barRest.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.MATCH_PARENT, 1f));
        barBg.addView(barRest);
        storage.addView(barBg);
        filesCapView = text("容量信息连接小主机后显示", 13, cSub, false);
        filesCapView.setPadding(0, dp(8), 0, 0);
        storage.addView(filesCapView);
        body.addView(storage);

        // 搜索
        LinearLayout searchCard = card();
        LinearLayout searchRow = new LinearLayout(this);
        searchRow.setOrientation(LinearLayout.HORIZONTAL);
        searchRow.setGravity(Gravity.CENTER_VERTICAL);
        filesSearchInput = new EditText(this);
        filesSearchInput.setHint("搜索小主机里的文件");
        filesSearchInput.setTextSize(SP_BODY);
        filesSearchInput.setSingleLine(true);
        filesSearchInput.setBackground(roundBg(cBg, RADIUS_INPUT));
        filesSearchInput.setPadding(dp(18), dp(12), dp(18), dp(12));
        filesSearchInput.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        searchRow.addView(filesSearchInput);
        Button searchBtn = smallButton("搜索");
        searchBtn.setOnClickListener(v -> searchFiles());
        searchRow.addView(searchBtn);
        searchCard.addView(searchRow);
        body.addView(searchCard);

        // 当前目录 + 操作
        LinearLayout listCard = card();
        LinearLayout headRow = new LinearLayout(this);
        headRow.setOrientation(LinearLayout.HORIZONTAL);
        headRow.setGravity(Gravity.CENTER_VERTICAL);
        filesBackBtn = smallButton("‹ 上级");
        filesBackBtn.setVisibility(View.GONE);
        filesBackBtn.setOnClickListener(v -> {
            filesSearchMode = false;
            filesPath = filesParent;
            refreshFiles();
        });
        headRow.addView(filesBackBtn);
        filesPathView = text("全部文件", 18, cText, true);
        filesPathView.setPadding(dp(6), 0, 0, 0);
        headRow.addView(filesPathView);
        listCard.addView(headRow);

        // 六分类网格大按钮：全部/照片/视频/文档/音乐/下载/备份，
        // 4 列两行（第二行末格留空占位保持等宽），图标+文字、整格可点，
        // 点选即过滤当前列表。未选白底（cBg）、选中蓝底白字，大圆角。
        String[] chipIcons = {"🗂", "🖼", "🎬", "📄", "🎵", "⬇", "💾"};
        String[] chipLabels = {"全部", "照片", "视频", "文档", "音乐", "下载", "备份"};
        for (int row = 0; row < 2; row++) {
            LinearLayout chipRow = new LinearLayout(this);
            chipRow.setOrientation(LinearLayout.HORIZONTAL);
            chipRow.setPadding(0, dp(row == 0 ? 12 : 8), 0, 0);
            for (int col = 0; col < 4; col++) {
                int i = row * 4 + col;
                LinearLayout.LayoutParams clp = new LinearLayout.LayoutParams(
                        0, dp(76), 1f);
                if (col > 0) clp.leftMargin = dp(8);
                if (i >= chipLabels.length) {
                    View spacer = new View(this);
                    spacer.setLayoutParams(clp);
                    chipRow.addView(spacer);
                    continue;
                }
                final int idx = i;
                TextView chip = text(chipIcons[i] + "\n" + chipLabels[i],
                        SP_HEAD, cText, true);
                chip.setGravity(Gravity.CENTER);
                chip.setPadding(dp(4), dp(10), dp(4), dp(10));
                chip.setLayoutParams(clp);
                chip.setContentDescription("只看" + chipLabels[i]);
                chip.setOnClickListener(v -> {
                    filesFilter = idx;
                    styleFilesChips();
                    renderFilteredFiles();
                });
                filesChips[i] = chip;
                chipRow.addView(chip);
            }
            listCard.addView(chipRow);
        }
        // 分类只是本地筛选已拉到的列表，如实说明范围，不冒充全盘分类
        filesChipNote = text("分类只筛选本文件夹内已显示的文件，不搜索子文件夹；"
                + "下载/备份按所在分类文件夹或扩展名判断",
                13, cSub, false);
        filesChipNote.setPadding(0, dp(8), 0, 0);
        listCard.addView(filesChipNote);
        styleFilesChips();

        LinearLayout actRow = new LinearLayout(this);
        actRow.setOrientation(LinearLayout.HORIZONTAL);
        actRow.setPadding(0, dp(10), 0, 0);
        Button uploadBtn = smallButton("⬆ 上传文件");
        uploadBtn.setOnClickListener(v -> pickUploadFile());
        actRow.addView(uploadBtn);
        Button mkdirBtn = smallButton("新建文件夹");
        mkdirBtn.setOnClickListener(v -> promptMkdir());
        actRow.addView(mkdirBtn);
        Button refreshBtn = smallButton("刷新");
        refreshBtn.setOnClickListener(v -> { checkChatConnection(); refreshFiles(); });
        actRow.addView(refreshBtn);
        listCard.addView(actRow);

        filesListView = new LinearLayout(this);
        filesListView.setOrientation(LinearLayout.VERTICAL);
        listCard.addView(filesListView);
        body.addView(listCard);

        // 最近文件（只在根目录显示）
        filesRecentCard = card();
        filesRecentCard.addView(text("最近文件", 18, cText, true));
        filesRecentView = new LinearLayout(this);
        filesRecentView.setOrientation(LinearLayout.VERTICAL);
        filesRecentCard.addView(filesRecentView);
        body.addView(filesRecentCard);
        return page;
    }

    protected Button smallButton(String s) {
        Button b = new Button(this);
        b.setText(s);
        b.setTextSize(SP_SUB + 1);
        b.setTypeface(Typeface.DEFAULT_BOLD);
        b.setTextColor(cText);
        b.setBackground(roundBg(cBg, RADIUS_BTN));
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.WRAP_CONTENT, dp(TOUCH_MIN));
        lp.leftMargin = dp(8);
        b.setLayoutParams(lp);
        return b;
    }

    protected String fmtSize(long bytes) {
        if (bytes < 1024) return bytes + " B";
        String[] units = {"KB", "MB", "GB", "TB"};
        double v = bytes;
        int i = -1;
        while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
        return String.format(Locale.CHINA, v >= 100 ? "%.0f %s" : "%.1f %s", v, units[i]);
    }

    protected String fmtTime(String iso) {
        if (iso == null || iso.length() < 16) return "";
        return iso.substring(0, 10) + " " + iso.substring(11, 16);
    }

    /** 进入文件页 / 点刷新：拉当前目录列表 + 容量；根目录再拉最近文件。 */
    protected void refreshFiles() {
        if (filesListView == null) return;
        String base = serverBase();
        if (base.isEmpty()) {
            filesStorageView.setText("未连接小主机（去“设置”填写服务器地址）");
            filesStorageView.setTextColor(cDanger);
            filesCapView.setText("连接后可浏览、上传、下载小主机里的文件");
            setFilesBar(0);
            showFilesEmpty("还没连接小主机。去“设置”填服务器地址并加入家庭后，"
                    + "这里就能看到小主机里的照片、视频和文档。");
            filesRecentCard.setVisibility(View.GONE);
            return;
        }
        if (filesLoading) return;
        filesLoading = true;
        filesStorageView.setText("正在连接：" + base);
        filesStorageView.setTextColor(cSub);
        final String reqPath = filesPath;
        final String expectedBase = base;
        ioExecute(() -> {
            try {
                String body = httpGet(base + "/api/files?path="
                        + URLEncoder.encode(reqPath, "UTF-8"));
                JSONObject o = new JSONObject(body);
                handler.post(() -> {
                    filesLoading = false;
                    if (!isKnownServerBase(expectedBase)) return;
                    renderFilesList(o);
                });
            } catch (Exception e) {
                handler.post(() -> {
                    filesLoading = false;
                    if (!isKnownServerBase(expectedBase)) return;
                    // 401/403 与断网分开说，不一律报“连不上”
                    filesStorageView.setText(connErrorLabel(e));
                    filesStorageView.setTextColor(cDanger);
                    filesCapView.setText(httpStatusOf(e) > 0
                            ? "处理好后点“刷新”重试。"
                            : "地址：" + base);
                    setFilesBar(0);
                    showFilesEmpty("暂时看不到文件，点“刷新”重试。");
                    filesRecentCard.setVisibility(View.GONE);
                });
            }
        });
    }

    protected void setFilesBar(float frac) {
        if (filesBarFill == null) return;
        frac = Math.max(0f, Math.min(1f, frac));
        LinearLayout.LayoutParams lp = (LinearLayout.LayoutParams)
                filesBarFill.getLayoutParams();
        lp.weight = frac;
        filesBarFill.setLayoutParams(lp);
        // 剩余部分由 barRest 的 weight 1 撑满时比例会偏，改用父容器权重和：
        // fill=frac、rest=1-frac 才能精确显示占比。
        LinearLayout parent = (LinearLayout) filesBarFill.getParent();
        if (parent != null && parent.getChildCount() > 1) {
            LinearLayout.LayoutParams rp = (LinearLayout.LayoutParams)
                    parent.getChildAt(1).getLayoutParams();
            rp.weight = 1f - frac;
            parent.getChildAt(1).setLayoutParams(rp);
        }
    }

    protected void renderFilesList(JSONObject o) {
        filesPath = o.optString("path", "");
        filesParent = o.optString("parent", "");
        filesSearchMode = false;
        filesPathView.setText(filesPath.isEmpty() ? "全部文件" : filesPath);
        filesBackBtn.setVisibility(filesPath.isEmpty() ? View.GONE : View.VISIBLE);

        JSONObject st = o.optJSONObject("storage");
        if (st != null && st.optBoolean("ok") && st.optLong("total_bytes") > 0) {
            long total = st.optLong("total_bytes");
            long free = st.optLong("free_bytes");
            long used = st.optLong("used_bytes", total - free);
            filesStorageView.setText("已连接小主机");
            filesStorageView.setTextColor(GREEN);
            filesCapView.setText("已用 " + fmtSize(used) + " / 共 " + fmtSize(total)
                    + "，剩余 " + fmtSize(free));
            setFilesBar((float) used / (float) total);
        } else {
            filesStorageView.setText("已连接小主机");
            filesStorageView.setTextColor(GREEN);
            filesCapView.setText("容量信息暂时读不到");
            setFilesBar(0);
        }

        filesEntriesCache = o.optJSONArray("entries");
        filesTruncated = o.optBoolean("truncated");
        if (filesChipNote != null) filesChipNote.setText(
                "分类只筛选本文件夹内已显示的文件，不搜索子文件夹；"
                        + "下载/备份按所在分类文件夹或扩展名判断");
        renderFilteredFiles();

        if (filesPath.isEmpty()) {
            filesRecentCard.setVisibility(View.VISIBLE);
            loadRecentFiles();
        } else {
            filesRecentCard.setVisibility(View.GONE);
        }
    }

    protected void loadRecentFiles() {
        String base = serverBase();
        if (base.isEmpty()) return;
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/api/files/recent?limit=20"));
                org.json.JSONArray arr = o.optJSONArray("entries");
                handler.post(() -> {
                    if (filesRecentView == null || !filesPath.isEmpty()
                            || !isKnownServerBase(base)) return;
                    filesRecentView.removeAllViews();
                    if (arr == null || arr.length() == 0) {
                        filesRecentView.addView(emptyRow("暂无文件，上传后会显示在这里。"));
                        return;
                    }
                    for (int i = 0; i < arr.length(); i++) {
                        JSONObject e = arr.optJSONObject(i);
                        if (e != null) filesRecentView.addView(entryRow(e));
                    }
                });
            } catch (Exception ignored) { }
        });
    }

    protected void searchFiles() {
        String base = serverBase();
        String q = filesSearchInput.getText().toString().trim();
        if (base.isEmpty()) {
            Toast.makeText(this, "先连接小主机再搜索", Toast.LENGTH_SHORT).show();
            return;
        }
        if (q.isEmpty()) { refreshFiles(); return; }
        filesStorageView.setText("正在搜索…");
        ioExecute(() -> {
            try {
                JSONObject o = new JSONObject(httpGet(base + "/api/files/search?q="
                        + URLEncoder.encode(q, "UTF-8")));
                org.json.JSONArray arr = o.optJSONArray("entries");
                handler.post(() -> {
                    if (!isKnownServerBase(base)) return;
                    filesSearchMode = true;
                    filesPathView.setText("搜索：“" + q + "”");
                    filesBackBtn.setVisibility(View.VISIBLE);
                    filesRecentCard.setVisibility(View.GONE);
                    filesEntriesCache = arr;
                    // 服务端给了 truncated 就如实透传，不假装结果完整
                    filesTruncated = o.optBoolean("truncated");
                    filesSearchQuery = q;
                    if (filesChipNote != null) filesChipNote.setText(
                            "分类只筛选本次搜索结果；"
                                    + "下载/备份按所在分类文件夹或扩展名判断");
                    renderFilteredFiles();
                });
            } catch (Exception e) {
                handler.post(() -> showFailureHelp("搜索文件",
                        connErrorLabel(e), this::searchFiles));
            }
        });
    }

    /** 分类大按钮选中态：选中蓝底白字，未选白底深字（深色模式随主题变量）。 */
    protected void styleFilesChips() {
        for (int i = 0; i < filesChips.length; i++) {
            if (filesChips[i] == null) continue;
            boolean sel = i == filesFilter;
            filesChips[i].setBackground(roundBg(sel ? GREEN : cBg, RADIUS_CARD));
            filesChips[i].setTextColor(sel ? Color.WHITE : cText);
        }
    }

    /** 服务端预置六分类目录名，下标与 filesFilter 1..6 对应。 */
    protected static final String[] FILE_CATEGORY_DIRS =
            {"照片", "视频", "文档", "音乐", "下载", "备份"};

    protected String fileExt(String name) {
        if (name == null) return "";
        int dot = name.lastIndexOf('.');
        if (dot < 0 || dot == name.length() - 1) return "";
        return name.substring(dot + 1).toLowerCase(Locale.ROOT);
    }

    protected boolean extIn(String ext, String... exts) {
        for (String e : exts) if (e.equals(ext)) return true;
        return false;
    }

    /**
     * 按扩展名判分类：1 照片 / 2 视频 / 3 文档 / 4 音乐 / 5 下载 / 6 备份 / 0 其他。
     * 压缩包/镜像（zip、tar、iso 等）既可能是下载也可能是备份，单值判定归下载；
     * 备份筛选另由 matchesFilesFilter 按备份扩展名集合放行，两边都能筛到。
     */
    protected int fileCategory(String name) {
        String ext = fileExt(name);
        if (ext.isEmpty()) return 0;
        if (extIn(ext, "jpg", "jpeg", "png", "gif", "webp", "heic",
                "heif", "bmp", "svg", "avif", "tif", "tiff")) return 1;
        if (extIn(ext, "mp4", "mov", "mkv", "avi", "webm", "m4v",
                "3gp", "flv", "wmv", "mpg", "mpeg", "m2ts")) return 2;
        if (extIn(ext, "pdf", "doc", "docx", "xls", "xlsx", "ppt",
                "pptx", "txt", "md", "csv", "rtf", "odt", "ods", "odp",
                "epub")) return 3;
        if (extIn(ext, "mp3", "wav", "flac", "aac", "ogg", "m4a",
                "wma", "opus", "amr", "aif", "aiff", "mid", "midi"))
            return 4;
        if (extIn(ext, "bak", "backup")) return 6;
        if (extIn(ext, "apk", "exe", "msi", "dmg", "pkg", "deb", "rpm",
                "iso", "img", "zip", "rar", "7z", "tar", "gz", "tgz",
                "bz2", "xz", "torrent", "crdownload", "part", "download"))
            return 5;
        return 0;
    }

    /**
     * 路径任一目录段是该分类目录名即算在该分类文件夹下。
     * includeLast=false 时不看最后一段（条目路径最后一段是文件名，
     * 文件恰好叫「备份」不算在备份文件夹里）；当前浏览目录本身传 true。
     */
    protected boolean inCategoryDir(String path, String dir,
                                    boolean includeLast) {
        if (path == null || path.isEmpty()) return false;
        String[] segs = path.split("/");
        int end = includeLast ? segs.length : segs.length - 1;
        for (int i = 0; i < end; i++)
            if (dir.equals(segs[i])) return true;
        return false;
    }

    /**
     * 条目是否命中当前分类（目录只在「全部」显示）。
     * 判定顺序：所在分类文件夹路径优先（服务端预置 照片/视频/文档/音乐/下载/备份，
     * 如「备份/手机.zip」「下载/安装包.apk」，搜索结果跨文件夹时靠路径识别），
     * 其次扩展名；下载/备份无专属媒体扩展名，主要靠路径，扩展名只作兜底
     * （安装包/压缩包归下载，.bak 及压缩包/镜像也算备份）。
     * 范围仍只是已拉到的本文件夹列表或本次搜索结果，不做全盘分类。
     */
    protected boolean matchesFilesFilter(JSONObject e) {
        if (filesFilter == 0) return true;
        if (e.optBoolean("is_dir")) return false;
        String dir = FILE_CATEGORY_DIRS[filesFilter - 1];
        if (inCategoryDir(e.optString("path"), dir, false)
                || (!filesSearchMode && inCategoryDir(filesPath, dir, true)))
            return true;
        String name = e.optString("name");
        if (filesFilter == 6)
            return extIn(fileExt(name), "bak", "backup", "zip", "rar",
                    "7z", "tar", "gz", "tgz", "bz2", "xz", "iso", "img");
        return fileCategory(name) == filesFilter;
    }

    /** 按当前分类过滤缓存列表渲染（目录只在「全部」显示）。 */
    protected void renderFilteredFiles() {
        if (filesListView == null) return;
        filesListView.removeAllViews();
        org.json.JSONArray arr = filesEntriesCache;
        if (arr == null || arr.length() == 0) {
            if (filesSearchMode) {
                filesListView.addView(emptyRow(
                        "没找到名字里带“" + filesSearchQuery + "”的文件。"));
                if (filesTruncated) filesListView.addView(emptyRow(
                        "搜索结果太多，只显示了前一部分，请缩小关键词。"));
            } else {
                filesListView.addView(emptyState("这个文件夹是空的",
                        "上传第一个文件进来，家人就能在这里看到。",
                        "上传文件", () -> pickUploadFile()));
            }
            return;
        }
        int shown = 0;
        if (filesFilter == 1) {
            // 照片分类：三列缩略图网格（点开仍走文件操作：下载/重命名/删除）
            LinearLayout gridRow = null;
            for (int i = 0; i < arr.length(); i++) {
                JSONObject e = arr.optJSONObject(i);
                if (e == null || !matchesFilesFilter(e)) continue;
                if (shown % 3 == 0) {
                    gridRow = new LinearLayout(this);
                    gridRow.setOrientation(LinearLayout.HORIZONTAL);
                    filesListView.addView(gridRow);
                }
                gridRow.addView(photoCell(e));
                shown++;
            }
            while (gridRow != null && gridRow.getChildCount() < 3) {
                View spacer = new View(this);
                spacer.setLayoutParams(new LinearLayout.LayoutParams(0, 1, 1f));
                gridRow.addView(spacer);
            }
        } else {
            for (int i = 0; i < arr.length(); i++) {
                JSONObject e = arr.optJSONObject(i);
                if (e == null) continue;
                if (!matchesFilesFilter(e)) continue;
                filesListView.addView(entryRow(e));
                shown++;
            }
        }
        if (shown == 0) {
            String[] names = {"全部", "照片", "视频", "文档", "音乐", "下载", "备份"};
            filesListView.addView(emptyRow((filesSearchMode
                    ? "本次搜索结果里暂无" : "本文件夹内暂无")
                    + names[filesFilter] + "，切换到「全部」看看。"));
        }
        if (filesTruncated) {
            filesListView.addView(emptyRow(filesSearchMode
                    ? "搜索结果太多，只显示了前一部分，请缩小关键词。"
                    : "文件太多，只显示了前 1000 个。"));
        }
    }

    protected View emptyRow(String s) {
        TextView t = text(s, 15, cSub, false);
        t.setPadding(0, dp(16), 0, dp(4));
        return t;
    }

    protected void showFilesEmpty(String s) {
        if (filesListView == null) return;
        filesEntriesCache = null; // 防分类按钮点击把旧列表渲染回来
        filesListView.removeAllViews();
        boolean noServer = serverBase().isEmpty();
        filesListView.addView(emptyState("暂无文件", s,
                noServer ? "去设置连接小主机" : "刷新重试",
                noServer ? () -> showPage(4) : () -> refreshFiles()));
    }

    private final java.util.Map<String, Bitmap> thumbCache =
            new java.util.LinkedHashMap<String, Bitmap>(64, 0.75f, true) {
                @Override protected boolean removeEldestEntry(
                        java.util.Map.Entry<String, Bitmap> eldest) {
                    return size() > 96;
                }
            };

    /** 照片网格一格：缩略图（异步下采样加载+缓存）+文件名，点开文件操作。 */
    protected View photoCell(JSONObject e) {
        final String name = e.optString("name");
        final String path = e.optString("path");
        final String mediaId = e.optString("media_id");
        final long size = e.optLong("size");
        LinearLayout cell = new LinearLayout(this);
        cell.setOrientation(LinearLayout.VERTICAL);
        cell.setPadding(dp(4), dp(4), dp(4), dp(4));
        cell.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        ImageView iv = new ImageView(this);
        iv.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, dp(110)));
        iv.setScaleType(ImageView.ScaleType.CENTER_CROP);
        iv.setBackground(roundBg(cBg, 12));
        iv.setTag(path + "|" + mediaId);
        cell.addView(iv);
        TextView label = text(name, 13, cText, false);
        label.setMaxLines(1);
        label.setEllipsize(android.text.TextUtils.TruncateAt.END);
        cell.addView(label);
        cell.setOnClickListener(v -> showFileActions(name, path, size, mediaId));
        loadThumb(iv, path, mediaId, size);
        return cell;
    }

    private void loadThumb(final ImageView iv, final String path,
                           final String mediaId, long size) {
        final String key = path + "|" + mediaId;
        synchronized (thumbCache) {
            Bitmap hit = thumbCache.get(key);
            if (hit != null) { iv.setImageBitmap(hit); return; }
        }
        // 太大的原图不拉缩略图（无服务端缩略图接口），留占位底色
        if (size > 20L * 1024 * 1024 || serverBase().isEmpty()) return;
        ioExecute(() -> {
            try {
                String url = mediaId != null && !mediaId.isEmpty()
                        ? serverBase() + "/api/media/"
                                + URLEncoder.encode(mediaId, "UTF-8")
                        : serverBase() + "/api/files/download?path="
                                + URLEncoder.encode(path, "UTF-8");
                HttpURLConnection c = openConn(url);
                try {
                    c.setConnectTimeout(5000);
                    c.setReadTimeout(30000);
                    authHeaders(c);
                    if (c.getResponseCode() != 200) return;
                    byte[] bytes;
                    try (InputStream in = c.getInputStream()) {
                        bytes = readAllBytesCompat(in);
                    }
                    BitmapFactory.Options bounds = new BitmapFactory.Options();
                    bounds.inJustDecodeBounds = true;
                    BitmapFactory.decodeByteArray(bytes, 0, bytes.length, bounds);
                    int sample = 1;
                    while (bounds.outWidth / (sample * 2) >= 320
                            && bounds.outHeight / (sample * 2) >= 320) sample *= 2;
                    BitmapFactory.Options opts = new BitmapFactory.Options();
                    opts.inSampleSize = sample;
                    final Bitmap bmp = BitmapFactory.decodeByteArray(
                            bytes, 0, bytes.length, opts);
                    if (bmp == null) return;
                    synchronized (thumbCache) { thumbCache.put(key, bmp); }
                    handler.post(() -> {
                        if (key.equals(iv.getTag())) iv.setImageBitmap(bmp);
                    });
                } finally {
                    c.disconnect();
                }
            } catch (Exception ignored) { }
        });
    }

    protected View entryRow(JSONObject e) {
        final String name = e.optString("name");
        final String path = e.optString("path");
        final boolean isDir = e.optBoolean("is_dir");
        final String mediaId = e.optString("media_id");
        final long size = e.optLong("size");
        String icon = e.optString("icon", isDir ? "📁" : "📎");
        String desc;
        if (isDir) {
            int count = e.optInt("count");
            desc = count + " 个文件 · " + fmtSize(size);
        } else {
            desc = fmtSize(size) + " · " + fmtTime(e.optString("modified"));
            if (!mediaId.isEmpty()) {
                desc += " · 聊天文件";
            } else if (filesSearchMode || filesPath.isEmpty()) {
                int slash = path.lastIndexOf('/');
                if (slash > 0) desc += " · " + path.substring(0, slash);
            }
        }
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(Gravity.CENTER_VERTICAL);
        row.setPadding(0, dp(12), 0, dp(2));
        TextView ic = text(icon, 20, cText, false);
        ic.setGravity(Gravity.CENTER);
        ic.setBackground(roundBg(cBg, 16));
        ic.setLayoutParams(new LinearLayout.LayoutParams(dp(44), dp(44)));
        row.addView(ic);
        LinearLayout col = new LinearLayout(this);
        col.setOrientation(LinearLayout.VERTICAL);
        col.setPadding(dp(14), 0, 0, 0);
        col.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        col.addView(text(name, 17, cText, true));
        col.addView(text(desc, 14, cSub, false));
        row.addView(col);
        row.addView(text(isDir ? "›" : "⬇", 18, cSub, false));
        row.setOnClickListener(v -> {
            if (isDir) {
                filesPath = path;
                refreshFiles();
            } else {
                showFileActions(name, path, size, mediaId);
            }
        });
        row.setOnLongClickListener(v -> {
            showFileActions(name, path, size, mediaId); return true;
        });
        return row;
    }

    protected boolean isCategoryPath(String path) {
        for (String c : FILE_CATEGORY_DIRS) if (c.equals(path)) return true;
        return false;
    }

    protected void showFileActions(String name, String path, long size, String mediaId) {
        boolean category = isCategoryPath(path) || !mediaId.isEmpty();
        java.util.List<String> items = new java.util.ArrayList<>();
        items.add("⬇ 下载到手机");
        if (!category) {
            items.add("✏️ 重命名");
            items.add("🗑 删除");
        }
        new AlertDialog.Builder(this).setTitle(name)
                .setItems(items.toArray(new String[0]), (d, which) -> {
                    String sel = items.get(which);
                    if (sel.contains("下载")) downloadNasFile(name, path, size, mediaId);
                    else if (sel.contains("重命名")) promptRename(name, path);
                    else confirmDelete(name, path);
                }).show();
    }

    // ---------- 上传 ----------

    protected void pickUploadFile() {
        if (serverBase().isEmpty()) {
            showFailureHelp("上传文件", "还没连接小主机，先去设置连接后再上传。",
                    null);
            return;
        }
        Intent i = new Intent(Intent.ACTION_OPEN_DOCUMENT);
        i.addCategory(Intent.CATEGORY_OPENABLE);
        i.setType("*/*");
        try {
            startActivityForResult(i, REQ_UPLOAD_FILE);
        } catch (Exception e) {
            showFailureHelp("选择文件", "打不开文件选择器。",
                    this::pickUploadFile);
        }
    }

    @Override
    protected void onActivityResult(int req, int result, Intent data) {
        if (req != REQ_UPLOAD_FILE) {
            super.onActivityResult(req, result, data);
            return;
        }
        if (result != RESULT_OK || data == null || data.getData() == null) return;
        Uri uri = data.getData();
        String name = "file";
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
        if (size > MAX_NAS_UPLOAD_BYTES) {
            Toast.makeText(this, "文件太大（最多 2GB）", Toast.LENGTH_LONG).show();
            return;
        }
        uploadNasFile(uri, name, size);
    }

    protected void uploadNasFile(Uri uri, String name, long size) {
        String base = serverBase();
        final String dir = filesSearchMode ? "" : filesPath;
        Toast.makeText(this, "正在上传 " + name + "…", Toast.LENGTH_SHORT).show();
        ioExecute(() -> {
            String err = null;
            HttpURLConnection c = null;
            try {
                String url = base + "/api/files/upload?path="
                        + URLEncoder.encode(dir, "UTF-8");
                c = openConn(url);
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(600000);
                c.setRequestProperty("Content-Type", "application/octet-stream");
                c.setRequestProperty("X-File-Name",
                        URLEncoder.encode(name, "UTF-8").replace("+", "%20"));
                authHeaders(c);
                if (size > 0) c.setFixedLengthStreamingMode(size);
                else c.setChunkedStreamingMode(8192);
                long sent = 0; int lastPct = -1; long lastToastAt = 0;
                InputStream rawIn = getContentResolver().openInputStream(uri);
                if (rawIn == null) throw new java.io.IOException("no input");
                try (InputStream in = rawIn;
                     OutputStream out = c.getOutputStream()) {
                    byte[] buf = new byte[16384]; int n;
                    while ((n = in.read(buf)) > 0) {
                        out.write(buf, 0, n);
                        sent += n;
                        if (size > 0) {
                            int pct = (int) (sent * 100 / size);
                            long now = System.currentTimeMillis();
                            if (pct != lastPct && pct > 0 && pct < 100 && pct % 25 == 0
                                    && now - lastToastAt >= 2500) {
                                lastPct = pct;
                                lastToastAt = now;
                                handler.post(() -> Toast.makeText(this,
                                        "上传 " + name + "：" + pct + "%",
                                        Toast.LENGTH_SHORT).show());
                            }
                        }
                    }
                }
                int code = c.getResponseCode();
                if (code < 200 || code >= 300) {
                    err = code == 401 ? "没权限：先在设置页加入家庭"
                            : code == 413 ? "文件太大（最多 2GB）"
                            : code == 400 ? "这种文件不能存（程序/脚本文件被拒绝）"
                            : "上传失败（" + code + "）";
                }
            } catch (Exception e) {
                err = "上传失败，请确认小主机在线";
            } finally {
                if (c != null) c.disconnect();
            }
            final String fErr = err;
            handler.post(() -> {
                if (fErr == null) {
                    Toast.makeText(this, "已存到小主机：" + name, Toast.LENGTH_LONG).show();
                    filesSearchMode = false;
                    filesPath = dir;
                    refreshFiles();
                } else {
                    showFailureHelp("备份到小主机", fErr,
                            () -> uploadNasFile(uri, name, size));
                }
            });
        });
    }

    // ---------- 下载 ----------

    protected void downloadNasFile(String name, String path, long size, String mediaId) {
        String base = serverBase();
        if (base.isEmpty()) return;
        Toast.makeText(this, "正在下载 " + name + "…", Toast.LENGTH_SHORT).show();
        ioExecute(() -> {
            HttpURLConnection c = null;
            Uri pendingUri = null;
            try {
                String dlUrl = mediaId != null && !mediaId.isEmpty()
                        ? base + "/api/media/"
                                + URLEncoder.encode(mediaId, "UTF-8")
                        : base + "/api/files/download?path="
                                + URLEncoder.encode(path, "UTF-8");
                c = openConn(dlUrl);
                c.setConnectTimeout(5000);
                c.setReadTimeout(600000);
                authHeaders(c);
                if (c.getResponseCode() != 200) throw new Exception("http");
                String safe = name.replaceAll("[\\\\/:*?\"<>|]", "_");
                // Android 10+ 存进系统「下载」目录（文件管理里能找到、能直接打开）；
                // 旧系统存应用专属目录。
                Uri saveUri = null;
                File saveFile = null;
                OutputStream fileOut;
                if (Build.VERSION.SDK_INT >= 29) {
                    android.content.ContentValues cv = new android.content.ContentValues();
                    cv.put(android.provider.MediaStore.Downloads.DISPLAY_NAME, safe);
                    cv.put(android.provider.MediaStore.Downloads.IS_PENDING, 1);
                    saveUri = getContentResolver().insert(
                            android.provider.MediaStore.Downloads.EXTERNAL_CONTENT_URI, cv);
                    if (saveUri == null) throw new Exception("mediastore");
                    pendingUri = saveUri;
                    fileOut = getContentResolver().openOutputStream(saveUri);
                    if (fileOut == null) throw new Exception("mediastore out");
                } else {
                    File extDir = getExternalFilesDir(null);
                    if (extDir == null) throw new Exception("no external dir");
                    File dir = new File(extDir, "downloads");
                    if (!dir.exists()) dir.mkdirs();
                    saveFile = new File(dir, safe);
                    for (int i = 1; saveFile.exists(); i++) {
                        int dot = safe.lastIndexOf('.');
                        String renamed = dot > 0
                                ? safe.substring(0, dot) + " (" + i + ")" + safe.substring(dot)
                                : safe + " (" + i + ")";
                        saveFile = new File(dir, renamed);
                    }
                    fileOut = new FileOutputStream(saveFile);
                }
                long got = 0; int lastPct = -1; long lastToastAt = 0;
                try (InputStream in = c.getInputStream(); OutputStream out = fileOut) {
                    byte[] buf = new byte[16384]; int n;
                    while ((n = in.read(buf)) > 0) {
                        out.write(buf, 0, n);
                        got += n;
                        if (size > 0) {
                            int pct = (int) (got * 100 / size);
                            long now = System.currentTimeMillis();
                            if (pct != lastPct && pct > 0 && pct < 100 && pct % 25 == 0
                                    && now - lastToastAt >= 2500) {
                                lastPct = pct;
                                lastToastAt = now;
                                handler.post(() -> Toast.makeText(this,
                                        "下载 " + name + "：" + pct + "%",
                                        Toast.LENGTH_SHORT).show());
                            }
                        }
                    }
                }
                if (saveUri != null && Build.VERSION.SDK_INT >= 29) {
                    android.content.ContentValues cv = new android.content.ContentValues();
                    cv.put(android.provider.MediaStore.Downloads.IS_PENDING, 0);
                    getContentResolver().update(saveUri, cv, null, null);
                }
                final Uri doneUri = saveUri;
                final File doneFile = saveFile;
                handler.post(() -> new AlertDialog.Builder(this)
                        .setTitle("下载完成")
                        .setMessage(name + "\n已保存到手机"
                                + (doneUri != null ? "「下载」目录"
                                        : doneFile != null
                                                ? "：" + doneFile.getAbsolutePath()
                                                : ""))
                        .setPositiveButton("打开", (d, w) -> {
                            if (doneUri != null) openDownloadedUri(doneUri, name);
                            else if (doneFile != null) openDownloadedFile(doneFile);
                        })
                        .setNeutralButton("分享", (d, w) -> {
                            Uri shareUri = doneUri != null ? doneUri
                                    : doneFile == null ? null
                                            : ShareProvider.uriForFile(this, doneFile);
                            shareFile(shareUri, name);
                        })
                        .setNegativeButton("关闭", null).show());
            } catch (Exception e) {
                // 下载中断时删掉 MediaStore 的 pending 占位，避免留不可见的残文件
                if (pendingUri != null) {
                    try {
                        getContentResolver().delete(pendingUri, null, null);
                    } catch (Exception ignored) {
                    }
                }
                handler.post(() -> showFailureHelp("下载文件",
                        "请确认小主机在线、手机连着同一 WiFi。",
                        () -> downloadNasFile(name, path, size, mediaId)));
            } finally {
                if (c != null) c.disconnect();
            }
        });
    }

    protected void openDownloadedUri(Uri uri, String name) {
        try {
            String mime = getContentResolver().getType(uri);
            Intent i = new Intent(Intent.ACTION_VIEW);
            i.setDataAndType(uri, mime == null ? "application/octet-stream" : mime);
            i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION);
            startActivity(i);
        } catch (Exception e) {
            Toast.makeText(this, "没有能打开这个文件的应用，文件在「下载」目录里",
                    Toast.LENGTH_LONG).show();
        }
    }

    protected void openDownloadedFile(File f) {
        // 不用 Uri.fromFile：targetSdk 34 下跨应用传 file:// 会抛
        // FileUriExposedException；走 ShareProvider 的 content:// 授权
        if (f == null) return;
        openSharedFile(f);
    }

    // ---------- 新建 / 重命名 / 删除 ----------

    protected void promptMkdir() {
        if (serverBase().isEmpty()) {
            Toast.makeText(this, "先在设置页连接小主机", Toast.LENGTH_LONG).show();
            return;
        }
        EditText input = new EditText(this);
        input.setHint("文件夹名字");
        new AlertDialog.Builder(this).setTitle("新建文件夹")
                .setView(input)
                .setPositiveButton("创建", (d, w) -> {
                    String name = input.getText().toString().trim();
                    if (name.isEmpty()) return;
                    fileOp("/api/files/mkdir",
                            "{\"path\":" + JSONObject.quote(filesSearchMode ? "" : filesPath)
                                    + ",\"name\":" + JSONObject.quote(name) + "}",
                            "已创建文件夹：" + name);
                })
                .setNegativeButton("取消", null).show();
    }

    protected void promptRename(String name, String path) {
        EditText input = new EditText(this);
        input.setText(name);
        input.setSelection(name.length());
        new AlertDialog.Builder(this).setTitle("重命名")
                .setView(input)
                .setPositiveButton("确定", (d, w) -> {
                    String nn = input.getText().toString().trim();
                    if (nn.isEmpty() || nn.equals(name)) return;
                    fileOp("/api/files/rename",
                            "{\"path\":" + JSONObject.quote(path)
                                    + ",\"new_name\":" + JSONObject.quote(nn) + "}",
                            "已重命名为：" + nn);
                })
                .setNegativeButton("取消", null).show();
    }

    protected void confirmDelete(String name, String path) {
        new AlertDialog.Builder(this).setTitle("删除？")
                .setMessage("确定删除小主机上的“" + name + "”吗？删了就找不回来了。")
                .setPositiveButton("删除", (d, w) -> fileOp("/api/files/delete",
                        "{\"path\":" + JSONObject.quote(path) + "}",
                        "已删除：" + name))
                .setNegativeButton("取消", null).show();
    }

    protected void fileOp(String apiPath, String json, String okMsg) {
        String base = serverBase();
        if (base.isEmpty()) return;
        ioExecute(() -> {
            String err = null;
            HttpURLConnection c = null;
            try {
                c = openConn(base + apiPath);
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(15000);
                c.setRequestProperty("Content-Type", "application/json");
                authHeaders(c);
                try (OutputStream out = c.getOutputStream()) {
                    out.write(json.getBytes(StandardCharsets.UTF_8));
                }
                int code = c.getResponseCode();
                if (code < 200 || code >= 300) {
                    err = code == 401 ? "没权限：先在设置页加入家庭"
                            : code == 409 ? "已经有同名的了，换个名字"
                            : code == 403 ? "分类文件夹不能改名或删除"
                            : "操作失败（" + code + "）";
                }
            } catch (Exception e) {
                err = "操作失败，请确认小主机在线";
            } finally {
                if (c != null) c.disconnect();
            }
            final String fErr = err;
            handler.post(() -> {
                Toast.makeText(this, fErr == null ? okMsg : fErr,
                        Toast.LENGTH_LONG).show();
                if (fErr == null) {
                    filesSearchMode = false;
                    refreshFiles();
                }
            });
        });
    }
}
