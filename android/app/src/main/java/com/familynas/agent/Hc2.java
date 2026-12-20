package com.familynas.agent;

import org.json.JSONObject;

import java.nio.charset.StandardCharsets;
import java.text.SimpleDateFormat;
import java.util.Base64;
import java.util.Date;
import java.util.Locale;

/**
 * 手动输入授权码解析：接受两种输入，二选一粘贴到「高级（组网自配）」同一个输入框。
 *   1. Tailscale 机密原文：tskey-auth-...
 *   2. HC2 授权码：HC2:<base64url(JSON)>，JSON 至少含 authKey，
 *      可选 controlURL / familyName / familyId / issuedBy / tsTarget / expiresAt。
 *      也兼容不带 HC2: 前缀的裸 base64url（旧码）。
 * 解析只在本机内存里做：不落盘、不打日志，摘要里不含机密原文。
 * HC2 里通常装的是一次性 auth key，只能在一台设备上用一次，
 * 调用方保存/下发前应提醒用户不要两处都用同一个码。
 */
final class Hc2 {
    private Hc2() {}

    static final class Parsed {
        boolean isHc2;
        String authKey = "";
        String controlUrl = "";
        String familyName = "";
        String issuedBy = "";
        long expiresAtMs = 0; // 0 = 码里没写有效期

        /** 给用户看的识别摘要，不含机密。 */
        String summary() {
            StringBuilder sb = new StringBuilder();
            if (isHc2) {
                sb.append("已识别 HC2 授权码");
                if (!familyName.isEmpty()) sb.append("（").append(familyName).append("）");
                if (expiresAtMs > 0) {
                    sb.append("，有效期至 ").append(new SimpleDateFormat(
                            "yyyy-MM-dd HH:mm", Locale.CHINA).format(new Date(expiresAtMs)));
                }
                sb.append("。注意：多为一次性码，只能用在一台设备，"
                        + "保存到本机和下发到小主机二选一，不要两处都用。");
            } else {
                sb.append("已识别 Tailscale 机密（tskey- 开头）。");
            }
            if (!controlUrl.isEmpty()) sb.append("控制面：").append(controlUrl);
            return sb.toString();
        }
    }

    static final class Result {
        Parsed parsed;   // 成功时非空
        String error = ""; // 失败时给用户看的原因
        boolean ok() { return parsed != null; }
    }

    /**
     * 解析输入框内容。manualControl 为控制面输入框的值：
     * 手填了以手填为准，没填才用 HC2 码里带的 controlURL。
     */
    static Result parse(String input, String manualControl) {
        Result r = new Result();
        String s = input == null ? "" : input.trim();
        String control = manualControl == null ? "" : manualControl.trim();
        if (s.isEmpty()) {
            r.error = "请先粘贴 Tailscale 机密（tskey-auth- 开头）或 HC2: 授权码";
            return r;
        }
        // 粘贴时常带换行/空格/引号，机密和 HC2 码本身都不含这些，直接去掉
        s = s.replaceAll("\\s+", "");
        if (s.length() >= 2 && ((s.startsWith("\"") && s.endsWith("\""))
                || (s.startsWith("'") && s.endsWith("'")))) {
            s = s.substring(1, s.length() - 1);
        }
        if (s.startsWith("tskey-")) {
            if (s.length() < 20) {
                r.error = "机密太短，请完整复制 tskey-auth- 开头的整串";
                return r;
            }
            Parsed p = new Parsed();
            p.isHc2 = false;
            p.authKey = s;
            p.controlUrl = control;
            r.parsed = p;
            return r;
        }
        // HC2：去掉前缀后 base64url 解码 JSON（与 agent 端 parseHC2Full 同格式）
        String body = s;
        boolean hasPrefix = body.regionMatches(true, 0, "HC2:", 0, 4);
        if (hasPrefix) body = body.substring(4);
        JSONObject o = null;
        try {
            String padded = body;
            int rem = padded.length() % 4;
            if (rem == 1) throw new IllegalArgumentException("bad length");
            if (rem > 0) padded += "====".substring(rem);
            byte[] raw = Base64.getUrlDecoder().decode(padded);
            o = new JSONObject(new String(raw, StandardCharsets.UTF_8));
        } catch (Exception e) {
            r.error = hasPrefix
                    ? "HC2 授权码无法解析，请确认整串复制完整、没有截断"
                    : "无法识别：请粘贴 tskey-auth- 开头的机密，或 HC2: 开头的授权码";
            return r;
        }
        Parsed p = new Parsed();
        p.isHc2 = true;
        p.authKey = firstNonEmpty(o.optString("authKey"), o.optString("auth_key")).trim();
        p.controlUrl = firstNonEmpty(o.optString("controlURL"),
                o.optString("control_url"), o.optString("controlUrl")).trim();
        p.familyName = firstNonEmpty(o.optString("familyName"),
                o.optString("family_name")).trim();
        p.issuedBy = o.optString("issuedBy").trim();
        p.expiresAtMs = parseExpiresAt(o);
        if (p.authKey.isEmpty()) {
            r.error = "HC2 授权码里没有机密（authKey），请重新生成授权码";
            return r;
        }
        if (!p.authKey.startsWith("tskey-") || p.authKey.length() < 20) {
            r.error = "HC2 授权码里的机密格式不正确，请重新生成授权码";
            return r;
        }
        if (p.expiresAtMs > 0 && p.expiresAtMs < System.currentTimeMillis()) {
            r.error = "HC2 授权码已过期（有效期至 " + new SimpleDateFormat(
                    "yyyy-MM-dd HH:mm", Locale.CHINA).format(new Date(p.expiresAtMs))
                    + "），请重新生成后再粘贴";
            return r;
        }
        if (!control.isEmpty()) p.controlUrl = control; // 手填控制面优先
        if (!p.controlUrl.isEmpty() && !p.controlUrl.startsWith("https://")) {
            r.error = "授权码里的控制面地址不正确（应为 https:// 开头）";
            return r;
        }
        r.parsed = p;
        return r;
    }

    private static String firstNonEmpty(String... vals) {
        for (String v : vals) if (v != null && !v.trim().isEmpty()) return v;
        return "";
    }

    /** expiresAt 兼容：秒/毫秒数字、数字字符串、ISO8601 字符串。解析不了按没写处理。 */
    private static long parseExpiresAt(JSONObject o) {
        Object v = o.opt("expiresAt");
        if (v == null) v = o.opt("expires_at");
        if (v == null) return 0;
        if (v instanceof Number) {
            long n = ((Number) v).longValue();
            if (n <= 0) return 0;
            return n < 100_000_000_000L ? n * 1000L : n; // 小于该值按秒
        }
        String s = String.valueOf(v).trim();
        if (s.isEmpty()) return 0;
        try {
            long n = Long.parseLong(s);
            if (n <= 0) return 0;
            return n < 100_000_000_000L ? n * 1000L : n;
        } catch (NumberFormatException ignored) {
        }
        String[] patterns = {
                "yyyy-MM-dd'T'HH:mm:ss.SSSXXX", "yyyy-MM-dd'T'HH:mm:ssXXX",
                "yyyy-MM-dd'T'HH:mm:ss.SSS'Z'", "yyyy-MM-dd'T'HH:mm:ss'Z'",
                "yyyy-MM-dd HH:mm:ss"};
        for (String pat : patterns) {
            try {
                SimpleDateFormat f = new SimpleDateFormat(pat, Locale.US);
                if (pat.endsWith("'Z'")) {
                    f.setTimeZone(java.util.TimeZone.getTimeZone("UTC"));
                }
                Date d = f.parse(s);
                if (d != null) return d.getTime();
            } catch (Exception ignored) {
            }
        }
        return 0;
    }
}
