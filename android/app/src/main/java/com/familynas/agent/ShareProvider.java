package com.familynas.agent;

import android.content.ContentProvider;
import android.content.ContentValues;
import android.content.Context;
import android.database.Cursor;
import android.database.MatrixCursor;
import android.net.Uri;
import android.os.ParcelFileDescriptor;
import android.provider.OpenableColumns;
import android.webkit.MimeTypeMap;

import java.io.File;
import java.io.FileNotFoundException;
import java.util.List;
import java.util.Locale;

/**
 * 只读文件分享 Provider（androidx FileProvider 的无依赖替代）。
 *
 * 背景：targetSdk 34 下 Uri.fromFile() 跨应用传文件会抛
 * FileUriExposedException；androidx.core 又不在依赖里、离线加依赖风险高，
 * 故用框架 ContentProvider 自己实现 FileProvider 的最小子集：
 * - exported=false + grantUriPermissions=true，靠 Intent 的
 *   FLAG_GRANT_READ_URI_PERMISSION 临时授权，别的 App 不能直接枚举；
 * - URI 形如 content://com.familynas.agent.share/<root>/<相对路径…>，
 *   root 只允许 cache / files / external-files 三个应用专属目录，
 *   且解析后做 canonical 路径校验，拒绝 ".." 穿越到目录外
 *   （含 agent-state、shared_prefs 等敏感文件）；
 * - 只读：openFile 只接受 "r"；insert/update/delete 一律拒绝。
 *
 * 注意：files 根目录下有 agent-state/（含 ui-token）与 agent.log，
 * 因此 files 根只放行 downloads/ 子目录；cache 与 external-files
 * 整个放行（里面只有语音/媒体缓存与下载文件）。
 */
public class ShareProvider extends ContentProvider {
    public static final String AUTHORITY = "com.familynas.agent.share";

    /** 为应用专属目录下的文件生成 content:// URI；不在放行范围返回 null。 */
    public static Uri uriForFile(Context ctx, File file) {
        if (ctx == null || file == null) return null;
        try {
            String[][] roots = {
                    {"cache", canonical(ctx.getCacheDir())},
                    {"files", canonical(new File(ctx.getFilesDir(), "downloads"))},
                    {"external", canonical(ctx.getExternalFilesDir(null))},
            };
            String path = file.getCanonicalPath();
            for (String[] root : roots) {
                if (root[1] == null) continue;
                if (path.equals(root[1]) || path.startsWith(root[1] + File.separator)) {
                    Uri.Builder b = new Uri.Builder()
                            .scheme("content").authority(AUTHORITY)
                            .appendPath(root[0]);
                    String rel = path.substring(root[1].length());
                    for (String seg : rel.split(File.separator)) {
                        if (!seg.isEmpty()) b.appendPath(seg);
                    }
                    return b.build();
                }
            }
        } catch (Exception ignored) {
        }
        return null;
    }

    private static String canonical(File f) {
        try {
            return f == null ? null : f.getCanonicalPath();
        } catch (Exception e) {
            return null;
        }
    }

    /** URI -> 真实文件；越界/不存在返回 null。 */
    private File resolve(Uri uri) {
        Context ctx = getContext();
        if (ctx == null || uri == null) return null;
        List<String> segs = uri.getPathSegments();
        if (segs.size() < 2) return null;
        File root;
        switch (segs.get(0)) {
            case "cache":
                root = ctx.getCacheDir();
                break;
            case "files":
                root = new File(ctx.getFilesDir(), "downloads");
                break;
            case "external":
                root = ctx.getExternalFilesDir(null);
                break;
            default:
                return null;
        }
        if (root == null) return null;
        try {
            File f = root;
            for (int i = 1; i < segs.size(); i++) {
                String seg = segs.get(i);
                if (seg.isEmpty() || seg.equals(".") || seg.equals("..")
                        || seg.contains("/") || seg.contains("\\")) {
                    return null;
                }
                f = new File(f, seg);
            }
            String rootPath = root.getCanonicalPath();
            String path = f.getCanonicalPath();
            if (!path.startsWith(rootPath + File.separator)) return null;
            return f.isFile() ? f : null;
        } catch (Exception e) {
            return null;
        }
    }

    @Override
    public boolean onCreate() {
        return true;
    }

    @Override
    public ParcelFileDescriptor openFile(Uri uri, String mode)
            throws FileNotFoundException {
        if (mode == null || !mode.startsWith("r") || mode.contains("w")) {
            throw new FileNotFoundException("read only");
        }
        File f = resolve(uri);
        if (f == null) throw new FileNotFoundException(String.valueOf(uri));
        return ParcelFileDescriptor.open(f, ParcelFileDescriptor.MODE_READ_ONLY);
    }

    @Override
    public String getType(Uri uri) {
        File f = resolve(uri);
        String name = f != null ? f.getName() : uri.getLastPathSegment();
        if (name != null) {
            int dot = name.lastIndexOf('.');
            if (dot > 0 && dot < name.length() - 1) {
                String mime = MimeTypeMap.getSingleton().getMimeTypeFromExtension(
                        name.substring(dot + 1).toLowerCase(Locale.ROOT));
                if (mime != null) return mime;
            }
        }
        return "application/octet-stream";
    }

    @Override
    public Cursor query(Uri uri, String[] projection, String selection,
                        String[] selectionArgs, String sortOrder) {
        File f = resolve(uri);
        if (f == null) return null;
        MatrixCursor c = new MatrixCursor(
                new String[]{OpenableColumns.DISPLAY_NAME, OpenableColumns.SIZE});
        c.addRow(new Object[]{f.getName(), f.length()});
        return c;
    }

    @Override
    public Uri insert(Uri uri, ContentValues values) {
        throw new UnsupportedOperationException("read only");
    }

    @Override
    public int update(Uri uri, ContentValues values, String selection,
                      String[] selectionArgs) {
        throw new UnsupportedOperationException("read only");
    }

    @Override
    public int delete(Uri uri, String selection, String[] selectionArgs) {
        throw new UnsupportedOperationException("read only");
    }
}
