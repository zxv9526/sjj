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
/** 模块：局域网发现与管理员配置下发。 */
abstract class NetModule extends FilesModule {
    protected void discoverHosts() {
        if (discovering) return;
        discovering = true;
        if (discoverBtn != null) {
            discoverBtn.setEnabled(false);
            discoverBtn.setText("正在查找小主机…");
        }
        ioExecute(() -> {
            java.util.Map<String, JSONObject> found = new java.util.LinkedHashMap<>();
            // 同机可能有两台 agent（APK 内置 + Termux 后端），标准端口
            // 8766 与备用端口 8768 各探一次；再合并 UDP 广播结果，
            // 不能探到一台就停，否则选中的那台可能根本不在列表里。
            for (int port : new int[]{8766, 8768}) {
                JSONObject local = fetchDiscover("127.0.0.1", port, 1500);
                if (local != null) putFound(found, "127.0.0.1", local);
            }
            for (java.util.Map.Entry<String, JSONObject> e
                    : udpDiscoverHosts().entrySet()) {
                putFound(found, e.getKey(), e.getValue());
            }
            if (found.isEmpty()) {
                handler.post(() -> {
                    if (discoverBtn != null)
                        discoverBtn.setText("广播无响应，正在扫描局域网…");
                });
                found = subnetScanHosts();
            }
            java.util.Map<String, JSONObject> result = found;
            handler.post(() -> finishDiscover(result));
        });
    }

    /** 发现回复是否带身份字段（公钥+指纹+签名齐全；真伪在保存前带 nonce 验）。 */
    protected static boolean hasIdentityFields(JSONObject o) {
        return o != null
                && !o.optString("identity_pubkey").trim().isEmpty()
                && !o.optString("identity_fingerprint").trim().isEmpty()
                && !o.optString("identity_sig").trim().isEmpty();
    }

    /**
     * 把一台发现结果并入列表：过滤掉 APK 内置 agent 自己（它不是小主机，
     * 选了也连不上 Termux 后端）；同 hostname 只留一条，优先带身份签名
     * 的一条（无签名同名机器不能把真机挤出列表），其次 127.0.0.1
     * （同机回环不受 VPN/局域网路由影响），其次保留先到的一条。
     */
    protected void putFound(java.util.Map<String, JSONObject> found,
                            String ip, JSONObject o) {
        if (o == null) return;
        String host = o.optString("hostname").trim();
        if (!host.isEmpty() && host.equals(agentHostname)) return;
        if (!host.isEmpty()) {
            for (java.util.Map.Entry<String, JSONObject> e
                    : new java.util.ArrayList<>(found.entrySet())) {
                if (host.equals(e.getValue().optString("hostname").trim())) {
                    boolean better = hasIdentityFields(o)
                            && !hasIdentityFields(e.getValue());
                    if (better || ("127.0.0.1".equals(ip)
                            && !"127.0.0.1".equals(e.getKey())
                            && hasIdentityFields(o)
                                    == hasIdentityFields(e.getValue()))) {
                        found.remove(e.getKey());
                        found.put(ip, o);
                    }
                    return;
                }
            }
        }
        if (!found.containsKey(ip)) found.put(ip, o);
    }

    protected void finishDiscover(java.util.Map<String, JSONObject> found) {
        discovering = false;
        if (discoverBtn != null) {
            discoverBtn.setEnabled(true);
            discoverBtn.setText("🔍 自动查找小主机");
        }
        if (found.isEmpty()) {
            Toast.makeText(this, "没找到小主机：请确认手机与小主机连同一 WiFi，"
                    + "且小主机已开机，再点“自动查找小主机”重试",
                    Toast.LENGTH_LONG).show();
            return;
        }
        java.util.List<String> ips = new java.util.ArrayList<>(found.keySet());
        if (ips.size() == 1) {
            JSONObject o = found.get(ips.get(0));
            String host = o.optString("hostname").trim();
            new AlertDialog.Builder(this).setTitle("确认使用这台小主机？")
                .setMessage((host.isEmpty() ? "小主机" : host) + "（" + displayIp(ips.get(0)) + ":" + discoverPort(o) + "）· "
                    + ((o.optBoolean("configured") && !o.optBoolean("need_activation")) ? "已配置" : "未配置")
                    + "\n请核对名称/IP 是你自己的小主机，确认后才保存地址。")
                .setNegativeButton("不是这台", null)
                .setPositiveButton("确认使用", (d,w) -> applyDiscovered(ips.get(0), o)).show();
            return;
        }
        String[] labels = new String[ips.size()];
        for (int i = 0; i < ips.size(); i++) {
            JSONObject o = found.get(ips.get(i));
            String host = o.optString("hostname").trim();
            boolean configured = o.optBoolean("configured")
                    && !o.optBoolean("need_activation");
            labels[i] = (host.isEmpty() ? "小主机" : host)
                    + "（" + displayIp(ips.get(i)) + ":" + discoverPort(o) + "）· "
                    + (configured ? "已配置" : "未配置");
        }
        new AlertDialog.Builder(this)
                .setTitle("找到多台小主机，选一台")
                .setItems(labels, (d, which) ->
                        applyDiscovered(ips.get(which), found.get(ips.get(which))))
                .setNegativeButton("取消", null)
                .show();
    }

    protected String displayIp(String ip) {
        return "127.0.0.1".equals(ip) ? "本机 " + ip : ip;
    }

    protected int discoverPort(JSONObject o) {
        int port = o.optInt("chat_port", 8766);
        return port > 0 && port <= 65535 ? port : 8766;
    }

    /**
     * 把选中的小主机地址填入 serverInput 并保存，随后探测聊天连接。
     * 保存前带 nonce 验身份签名：同机双 agent 时局域网 IP 可能被 VPN
     * 路由吞掉、或端口上是另一台 agent，优先试 127.0.0.1（选中地址
     * 是本机 IP 时）。验签不过/无签名同名一律不保存、不清令牌
     * （fail-closed），旧版本小主机请手动填地址保存。
     */
    protected void applyDiscovered(String ip, JSONObject o) {
        int port = discoverPort(o);
        String host = o.optString("hostname").trim();
        java.util.List<String> candidates = new java.util.ArrayList<>();
        if ("127.0.0.1".equals(ip) || localIPv4Addresses(false).contains(ip)) {
            candidates.add("127.0.0.1");
        }
        if (!candidates.contains(ip)) candidates.add(ip);
        // 已保存小主机的名字/身份指纹（主线程先读好，验证线程只比对）
        String knownHost = pref(KEY_SERVER_HOSTNAME);
        String knownFp = pref(KEY_SERVER_IDENTITY);
        ioExecute(() -> {
            String chosen = null;
            String chosenFp = "";
            String chosenHost = "";
            boolean sawUnsignedSameName = false;
            for (String cand : candidates) {
                String nonce = identityNonce();
                JSONObject probe = fetchDiscover(cand, port, 2000, nonce);
                if (probe == null) continue;
                String probeHost = probe.optString("hostname").trim();
                if (!host.isEmpty() && !host.equals(probeHost)) continue;
                // 身份 fail-closed：hostname 对上不算数，必须验签通过。
                // 无签名/签名验不过（旧 agent 或同名仿冒）一律不保存、
                // 不清令牌——宁可让用户手动填地址，也不能把令牌发给
                // 一台只会报同名的机器。
                String fp = verifyIdentity(probe, nonce);
                if (fp.isEmpty()) {
                    if (!knownHost.isEmpty() && knownHost.equals(probeHost)) {
                        sawUnsignedSameName = true;
                    }
                    continue;
                }
                // 同名但指纹与已保存身份不同：仿冒或重装换了身份，
                // 发现路径不保存不清令牌；确是自己的机器重装了，
                // 走手动填地址保存（会二次确认）再重新加入。
                if (!knownFp.isEmpty() && !fp.equals(knownFp)
                        && probeHost.equals(knownHost)) {
                    sawUnsignedSameName = true;
                    continue;
                }
                chosen = cand;
                chosenFp = fp;
                chosenHost = probeHost;
                break;
            }
            String verifiedFp = chosenFp;
            String verifiedHost = chosenHost;
            boolean verified = chosen != null;
            boolean unsignedSameName = sawUnsignedSameName;
            String addr = "http://" + (verified ? chosen : ip) + ":" + port;
            handler.post(() -> {
                if (!verified) {
                    // 验证失败：不保存地址、不清令牌、不动现有连接，
                    // 避免一次误发现就把已加入的家庭配置冲掉。
                    Toast.makeText(this, unsignedSameName
                            ? "没保存：发现一台同名机器（" + knownHost
                                    + "）但身份签名验不过，可能不是你的小主机，"
                                    + "或它重装后换了身份。已保留原地址和加入状态；"
                                    + "确认是自己的小主机后，可在设置页手动填地址保存"
                            : "验证没通过：刚没连上选中的小主机"
                                    + (host.isEmpty() ? "" : "（" + host + "）")
                                    + "，或它没有身份签名（版本太旧）。"
                                    + "已保留原地址和加入状态，请确认小主机在线、"
                                    + "手机连同一 WiFi 后重新自动查找，"
                                    + "或在设置页手动填地址保存",
                            Toast.LENGTH_LONG).show();
                    return;
                }
                serverInput.setText(addr);
                boolean clearedTokens = saveServerAddress(addr, verifiedHost, verifiedFp);
                String msg = "已找到小主机" + (verifiedHost.isEmpty() ? "" : "（" + verifiedHost + "）")
                        + "，已填入并保存：" + addr;
                if (clearedTokens) {
                    msg += "。服务器已更换，请在设置页重新加入家庭";
                }
                if (!o.optBoolean("configured") || o.optBoolean("need_activation")) {
                    msg += "。它尚未配置组网，管理员可在下方粘贴机密或 HC2: 授权码后点“下发组网配置到小主机”";
                }
                Toast.makeText(this, msg, Toast.LENGTH_LONG).show();
                checkChatConnection();
            });
        });
    }

    /** UDP 广播发现：发 "FAMILY_NAS_DISCOVER v1" 到 8767，收集约 2 秒的 JSON 回复。 */
    protected java.util.Map<String, JSONObject> udpDiscoverHosts() {
        java.util.Map<String, JSONObject> found = new java.util.LinkedHashMap<>();
        WifiManager.MulticastLock lock = null;
        DatagramSocket socket = null;
        try {
            try {
                WifiManager wm = (WifiManager) getApplicationContext()
                        .getSystemService(WIFI_SERVICE);
                if (wm != null) {
                    lock = wm.createMulticastLock("family-nas-discover");
                    lock.setReferenceCounted(false);
                    lock.acquire();
                }
            } catch (Exception ignored) {
                // 拿不到组播锁也照常广播，多数机型广播包不受影响
            }
            socket = new DatagramSocket();
            socket.setBroadcast(true);
            byte[] payload = "FAMILY_NAS_DISCOVER v1"
                    .getBytes(StandardCharsets.UTF_8);
            java.util.Set<String> targets = new java.util.LinkedHashSet<>();
            targets.add("255.255.255.255");
            targets.addAll(localIPv4Addresses(true));
            sendDiscover(socket, payload, targets);
            long start = System.currentTimeMillis();
            long deadline = start + 2000;
            boolean resent = false;
            byte[] buf = new byte[4096];
            while (System.currentTimeMillis() < deadline) {
                socket.setSoTimeout((int) Math.max(50,
                        Math.min(300, deadline - System.currentTimeMillis())));
                DatagramPacket packet = new DatagramPacket(buf, buf.length);
                try {
                    socket.receive(packet);
                } catch (SocketTimeoutException e) {
                    // 中途补发一次，防首包丢失
                    if (!resent && System.currentTimeMillis() - start >= 700) {
                        resent = true;
                        try {
                            sendDiscover(socket, payload, targets);
                        } catch (Exception ignored) {
                        }
                    }
                    continue;
                }
                String ip = packet.getAddress() == null ? ""
                        : packet.getAddress().getHostAddress();
                if (ip == null || !isPrivateIPv4(ip)) continue;
                try {
                    JSONObject o = new JSONObject(new String(packet.getData(),
                            packet.getOffset(), packet.getLength(),
                            StandardCharsets.UTF_8));
                    if ("family-nas".equals(o.optString("service"))) {
                        found.put(ip, o);
                    }
                } catch (Exception ignored) {
                    // 非本协议的广播包，忽略
                }
            }
        } catch (Exception ignored) {
            // 广播失败时由子网扫描兜底
        } finally {
            if (socket != null) socket.close();
            if (lock != null && lock.isHeld()) {
                try {
                    lock.release();
                } catch (Exception ignored) {
                }
            }
        }
        return found;
    }

    protected void sendDiscover(DatagramSocket socket, byte[] payload,
                              java.util.Set<String> targets) throws Exception {
        // 标准发现端口 8767 + 同机双 agent 备用端口 8770 都发，
        // 后启动的那台 agent 在备用端口上也能被发现。
        for (String target : targets) {
            for (int port : new int[]{8767, 8770}) {
                socket.send(new DatagramPacket(payload, payload.length,
                        InetAddress.getByName(target), port));
            }
        }
    }

    /** 子网扫描兜底：并发扫本机 /24 网段的 :8766/api/discover（只扫私有网段）。 */
    protected java.util.Map<String, JSONObject> subnetScanHosts() {
        java.util.Map<String, JSONObject> found =
                java.util.Collections.synchronizedMap(new java.util.LinkedHashMap<>());
        java.util.List<String> mine = localIPv4Addresses(false);
        java.util.Set<String> prefixes = new java.util.LinkedHashSet<>();
        for (String ip : mine) {
            int dot = ip.lastIndexOf('.');
            if (dot > 0) prefixes.add(ip.substring(0, dot + 1));
        }
        if (prefixes.isEmpty()) return new java.util.LinkedHashMap<>();
        ExecutorService pool = Executors.newFixedThreadPool(32);
        java.util.List<java.util.concurrent.Future<?>> futures =
                new java.util.ArrayList<>();
        for (String prefix : prefixes) {
            for (int i = 1; i <= 254; i++) {
                String host = prefix + i;
                if (mine.contains(host)) continue;
                futures.add(pool.submit(() -> {
                    for (int port : new int[]{8766, 8768}) {
                        JSONObject o = fetchDiscover(host, port, 400);
                        if (o != null) {
                            synchronized (found) {
                                putFound(found, host, o);
                            }
                        }
                    }
                }));
            }
        }
        pool.shutdown();
        try {
            if (!pool.awaitTermination(20, java.util.concurrent.TimeUnit.SECONDS)) {
                pool.shutdownNow(); // 超时别留 32 个扫描线程挂着
            }
        } catch (InterruptedException e) {
            pool.shutdownNow();
            Thread.currentThread().interrupt();
        }
        synchronized (found) {
            return new java.util.LinkedHashMap<>(found);
        }
    }

    /** 裸连 GET /api/discover（不带任何令牌头，避免把令牌发给局域网里每台设备）。 */
    protected JSONObject fetchDiscover(String ip, int port, int timeoutMs) {
        return fetchDiscover(ip, port, timeoutMs, "");
    }

    protected JSONObject fetchDiscover(String ip, int port, int timeoutMs,
                                       String nonce) {
        HttpURLConnection c = null;
        try {
            c = (HttpURLConnection) new URL(
                    "http://" + ip + ":" + port + "/api/discover"
                            + (nonce == null || nonce.isEmpty() ? ""
                                    : "?nonce=" + nonce)).openConnection();
            c.setConnectTimeout(timeoutMs);
            c.setReadTimeout(timeoutMs + 200);
            if (c.getResponseCode() != 200) return null;
            String body = new String(readAllBytesCompat(c.getInputStream()),
                    StandardCharsets.UTF_8);
            JSONObject o = new JSONObject(body);
            return "family-nas".equals(o.optString("service")) ? o : null;
        } catch (Exception e) {
            return null;
        } finally {
            if (c != null) c.disconnect();
        }
    }

    /** 本机私有 IPv4 地址（wantBroadcast 时返回对应子网广播地址），不含回环。 */
    protected java.util.List<String> localIPv4Addresses(boolean wantBroadcast) {
        java.util.Set<String> out = new java.util.LinkedHashSet<>();
        try {
            java.util.Enumeration<NetworkInterface> ifs =
                    NetworkInterface.getNetworkInterfaces();
            while (ifs != null && ifs.hasMoreElements()) {
                NetworkInterface ni = ifs.nextElement();
                try {
                    if (!ni.isUp() || ni.isLoopback()) continue;
                } catch (Exception e) {
                    continue;
                }
                for (InterfaceAddress ia : ni.getInterfaceAddresses()) {
                    InetAddress addr = ia.getAddress();
                    if (!(addr instanceof Inet4Address)) continue;
                    String ip = addr.getHostAddress();
                    if (ip == null || !isPrivateIPv4(ip)
                            || ip.startsWith("127.")) continue;
                    if (wantBroadcast) {
                        InetAddress b = ia.getBroadcast();
                        if (b != null && b.getHostAddress() != null) {
                            out.add(b.getHostAddress());
                        }
                    } else {
                        out.add(ip);
                    }
                }
            }
        } catch (Exception ignored) {
        }
        return new java.util.ArrayList<>(out);
    }

    protected boolean isPrivateIPv4(String ip) {
        String[] parts = ip.split("\\.");
        if (parts.length != 4) return false;
        try {
            int a = Integer.parseInt(parts[0]);
            int b = Integer.parseInt(parts[1]);
            return a == 10 || a == 127 || (a == 172 && b >= 16 && b <= 31)
                    || (a == 192 && b == 168);
        } catch (NumberFormatException e) {
            return false;
        }
    }

    /**
     * 下发前先验目标身份：GET 目标 /api/discover?nonce=（裸连不带任何机密/令牌），
     * 验签名（payload nonce|hostname|chat_port|configured|current_system）通过后
     * 弹确认框显示 hostname + 指纹短码，用户核对确认才下发；验不过不下发机密。
     * 确认后 POST 目标 /api/admin/config，机主令牌填了才带 X-Agent-Token。
     */
    protected void pushAdminConfigToHost() {
        if (serverInput == null || authKeyInput == null || controlInput == null) return;
        String base0 = normalizeServerUrl(serverInput.getText().toString());
        if (base0.isEmpty()) {
            Toast.makeText(this, "请先填家庭服务器地址，或点“自动查找小主机”",
                    Toast.LENGTH_LONG).show();
            return;
        }
        // 先在本机解析 tskey/HC2，解析不过不验身份、不发请求，避免白烧一次性码
        Hc2.Result r = Hc2.parse(authKeyInput.getText().toString(),
                controlInput.getText().toString());
        if (!r.ok()) {
            Toast.makeText(this, r.error, Toast.LENGTH_LONG).show();
            return;
        }
        if (pushAdminBtn != null) {
            pushAdminBtn.setEnabled(false);
            pushAdminBtn.setText("正在验证小主机身份…");
        }
        ioExecute(() -> {
            JSONObject o = fetchDiscoverUrl(base0);
            String fp = o == null ? "" : verifyIdentity(o, o.optString("_nonce"));
            String host = o == null ? "" : o.optString("hostname").trim();
            handler.post(() -> {
                if (pushAdminBtn != null) {
                    pushAdminBtn.setEnabled(true);
                    pushAdminBtn.setText("下发组网配置到小主机");
                }
                if (fp.isEmpty() || host.isEmpty()) {
                    Toast.makeText(this, "身份验证没通过，未下发机密："
                            + "连不上目标，或对方签名验不过（可能不是你的小主机，"
                            + "或小主机版本太旧）。请核对地址后重试",
                            Toast.LENGTH_LONG).show();
                    return;
                }
                String extra = r.parsed.isHc2
                        ? "\n" + r.parsed.summary()
                                + "\n确认后授权码将用于这台小主机，不能再保存到本机。"
                        : "";
                new AlertDialog.Builder(this).setTitle("确认下发到这台小主机？")
                    .setMessage("目标：" + base0
                            + "\n小主机：" + host
                            + "\n身份指纹：" + fingerprintShort(fp)
                            + "\n当前系统：" + (o.optString("current_system").trim().isEmpty()
                                    ? "未知" : o.optString("current_system").trim())
                            + " · " + (o.optBoolean("configured") ? "已配置组网" : "未配置组网")
                            + "\n已验签名，请核对名称/指纹是你的小主机，确认后再下发组网机密。"
                            + extra)
                    .setNegativeButton("取消", null)
                    .setPositiveButton("确认下发",
                            (d, w) -> doPushAdminConfigToHost(r.parsed, base0, host, fp))
                    .show();
            });
        });
    }

    /** 指纹短码：前 8 + 后 4 位，够人工核对又不占满确认框。 */
    protected static String fingerprintShort(String fp) {
        if (fp == null || fp.length() <= 12) return fp == null ? "" : fp;
        return fp.substring(0, 8) + "…" + fp.substring(fp.length() - 4);
    }

    /**
     * 裸连 GET <base>/api/discover?nonce=<随机>（不带令牌/机密头），
     * 返回 JSON 并把本次 nonce 塞进 _nonce 供 verifyIdentity 用；失败返回 null。
     */
    protected JSONObject fetchDiscoverUrl(String base) {
        String nonce = identityNonce();
        HttpURLConnection c = null;
        try {
            c = openConn(base + "/api/discover?nonce=" + nonce);
            c.setConnectTimeout(5000);
            c.setReadTimeout(5000);
            if (c.getResponseCode() != 200) return null;
            JSONObject o = new JSONObject(new String(
                    readAllBytesCompat(c.getInputStream()),
                    StandardCharsets.UTF_8));
            if (!"family-nas".equals(o.optString("service"))) return null;
            o.put("_nonce", nonce);
            return o;
        } catch (Exception e) {
            return null;
        } finally {
            if (c != null) c.disconnect();
        }
    }

    protected void doPushAdminConfigToHost(Hc2.Parsed parsed, String verifiedBase,
                                           String verifiedHost, String verifiedFp) {
        // 只下发到刚验过身份的那个地址，不重读输入框（防确认期间地址被改）
        String base = verifiedBase == null ? "" : verifiedBase;
        if (base.isEmpty()) {
            Toast.makeText(this, "请先填家庭服务器地址，或点“自动查找小主机”",
                    Toast.LENGTH_LONG).show();
            return;
        }
        // 只下发解析出的机密原文，不把整串 HC2 码发过去
        String key = parsed.authKey;
        String control = parsed.controlUrl;
        String ownerToken = ownerTokenInput.getText().toString().trim();
        String setupCode = setupCodeInput == null ? "" : setupCodeInput.getText().toString().trim();
        if (pushAdminBtn != null) {
            pushAdminBtn.setEnabled(false);
            pushAdminBtn.setText("正在下发到小主机…");
        }
        String target = base;
        ioExecute(() -> {
            String msg;
            boolean ok = false;
            HttpURLConnection c = null;
            try {
                // 下发前再验一次身份且指纹须与确认框一致，验不过绝不发机密
                JSONObject probe = fetchDiscoverUrl(target);
                String fp2 = probe == null ? ""
                        : verifyIdentity(probe, probe.optString("_nonce"));
                if (fp2.isEmpty() || !fp2.equals(verifiedFp)) {
                    throw new Exception("identity");
                }
                c = openConn(target + "/api/admin/config");
                c.setRequestMethod("POST");
                c.setDoOutput(true);
                c.setConnectTimeout(5000);
                c.setReadTimeout(5000);
                c.setRequestProperty("Content-Type", "application/json");
                if (!ownerToken.isEmpty()) {
                    c.setRequestProperty("X-Agent-Token", ownerToken);
                }
                JSONObject body = new JSONObject()
                        .put("auth_key", key).put("control_url", control).put("setup_code", setupCode);
                try (OutputStream out = c.getOutputStream()) {
                    out.write(body.toString().getBytes(StandardCharsets.UTF_8));
                }
                int code = c.getResponseCode();
                InputStream in = code >= 200 && code < 300
                        ? c.getInputStream() : c.getErrorStream();
                String resp = in == null ? "" : new String(readAllBytesCompat(in),
                        StandardCharsets.UTF_8);
                JSONObject r = null;
                try {
                    r = new JSONObject(resp);
                } catch (Exception ignored) {
                }
                ok = code >= 200 && code < 300 && r != null && r.optBoolean("ok");
                if (ok) {
                    msg = r.optBoolean("restart_required")
                            ? "已下发到小主机，正在自动重连"
                            : "已下发到小主机，小主机将连接组网…";
                } else {
                    String err = r == null ? "" : r.optString("error", "").trim();
                    msg = "下发失败：" + (err.isEmpty() ? "小主机返回 " + code : err);
                    if ((code == 401 || code == 403) && ownerToken.isEmpty()) {
                        msg += "（已配置过的小主机改配置需填机主令牌）";
                    }
                }
            } catch (Exception e) {
                msg = "identity".equals(e.getMessage())
                        ? "下发失败：身份验证没通过，机密未发送。请核对小主机后重试"
                        : "下发失败：连不上小主机，请确认地址正确、"
                                + "与小主机连同一 WiFi 且小主机已开机";
            } finally {
                if (c != null) c.disconnect();
            }
            boolean success = ok;
            String m = msg;
            handler.post(() -> {
                if (pushAdminBtn != null) {
                    pushAdminBtn.setEnabled(true);
                    pushAdminBtn.setText("下发组网配置到小主机");
                }
                boolean clearedTokens = false;
                if (success) {
                    // 下发用的地址与控制面一并保存，机密与机主令牌不留明文
                    serverInput.setText(target);
                    clearedTokens = saveServerAddress(target, verifiedHost, verifiedFp);
                    getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                            .putString("ts_control_url", control).apply();
                    authKeyInput.setText("");
                    ownerTokenInput.setText(""); if (setupCodeInput != null) setupCodeInput.setText("");
                    checkChatConnection();
                }
                Toast.makeText(this, m + (clearedTokens
                        ? "。服务器已更换，请重新加入家庭" : ""),
                        Toast.LENGTH_LONG).show();
            });
        });
    }

    // ---------- agent 启停与状态轮询 ----------

}
