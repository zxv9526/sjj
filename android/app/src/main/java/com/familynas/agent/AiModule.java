package com.familynas.agent;

import android.app.AlertDialog;
import android.content.SharedPreferences;
import android.graphics.Color;
import android.text.InputType;
import android.view.Gravity;
import android.view.View;
import android.widget.Button;
import android.widget.HorizontalScrollView;
import android.widget.EditText;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import org.json.JSONArray;
import org.json.JSONObject;

import java.io.OutputStream;
import java.net.HttpURLConnection;
import java.net.URL;
import java.nio.charset.StandardCharsets;
import java.text.SimpleDateFormat;
import java.util.Date;
import java.util.Locale;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * 模块：AI 助手页（底部导航「🤖 AI」）。
 * 默认离线运行：本地规则问答，不联网、不上传聊天内容，
 * 覆盖家庭 NAS 常见问题、时间日期、简单计算、闲聊。
 * 可选在线：管理员在「AI 设置」里填 OpenAI 兼容接口地址/Key/模型后，
 * 优先走在线接口，失败自动回退离线回答。Key 只存本机 SharedPreferences。
 */
abstract class AiModule extends SettingsModule {
    protected static final String KEY_AI_URL = "ai_api_url";
    protected static final String KEY_AI_KEY = "ai_api_key";
    protected static final String KEY_AI_MODEL = "ai_model";
    protected static final String KEY_AI_NAME = "ai_user_name";

    protected LinearLayout aiPage;
    protected LinearLayout aiMsgList;
    protected ScrollView aiScroll;
    protected EditText aiInput;
    protected TextView aiStatusView;
    protected boolean aiBusy;

    protected LinearLayout buildAiPage() {
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setBackgroundColor(cChatBg);

        LinearLayout header = new LinearLayout(this);
        header.setOrientation(LinearLayout.VERTICAL);
        header.setBackgroundColor(cBg);
        LinearLayout titleRow = new LinearLayout(this);
        titleRow.setOrientation(LinearLayout.HORIZONTAL);
        titleRow.setGravity(Gravity.CENTER_VERTICAL);
        TextView title = pageTitle("AI 助手");
        title.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        titleRow.addView(title);
        TextView cfgBtn = text("⚙ AI 设置", 15, cSub, true);
        cfgBtn.setMinHeight(dp(TOUCH_MIN));
        cfgBtn.setGravity(Gravity.CENTER);
        cfgBtn.setPadding(dp(12), dp(12), dp(20), dp(12));
        cfgBtn.setOnClickListener(v -> showAiConfig());
        titleRow.addView(cfgBtn);
        header.addView(titleRow);
        aiStatusView = text("", 14, cSub, false);
        aiStatusView.setPadding(dp(20), 0, dp(20), dp(12));
        header.addView(aiStatusView);
        page.addView(header);
        refreshAiStatus();

        // 快捷提问（横向滚动，不挤压变形）
        LinearLayout chips = new LinearLayout(this);
        chips.setOrientation(LinearLayout.HORIZONTAL);
        chips.setPadding(dp(12), dp(10), dp(12), dp(2));
        String[] quick = {"怎么连接小主机", "现在几点", "讲个笑话", "你能做什么"};
        for (String q : quick) {
            TextView chip = text(q, 15, cText, false);
            chip.setBackground(roundBg(cPill, 24));
            chip.setMinHeight(dp(TOUCH_MIN));
            chip.setGravity(Gravity.CENTER);
            chip.setPadding(dp(14), dp(10), dp(14), dp(10));
            LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                    LinearLayout.LayoutParams.WRAP_CONTENT,
                    LinearLayout.LayoutParams.WRAP_CONTENT);
            lp.rightMargin = dp(8);
            chip.setLayoutParams(lp);
            chip.setOnClickListener(v -> askAi(q));
            chips.addView(chip);
        }
        HorizontalScrollView chipsScroll = new HorizontalScrollView(this);
        chipsScroll.setHorizontalScrollBarEnabled(false);
        chipsScroll.addView(chips);
        page.addView(chipsScroll);

        aiScroll = new ScrollView(this);
        aiScroll.setLayoutParams(new LinearLayout.LayoutParams(
                LinearLayout.LayoutParams.MATCH_PARENT, 0, 1f));
        aiMsgList = new LinearLayout(this);
        aiMsgList.setOrientation(LinearLayout.VERTICAL);
        aiMsgList.setPadding(dp(14), dp(10), dp(14), dp(10));
        aiScroll.addView(aiMsgList);
        page.addView(aiScroll);

        LinearLayout inputRow = new LinearLayout(this);
        inputRow.setOrientation(LinearLayout.HORIZONTAL);
        inputRow.setGravity(Gravity.CENTER_VERTICAL);
        inputRow.setBackgroundColor(cBg);
        inputRow.setPadding(dp(12), dp(10), dp(12), dp(10));
        aiInput = new EditText(this);
        aiInput.setHint("问 AI，离线也能答");
        aiInput.setTextSize(SP_BODY);
        aiInput.setMaxLines(4);
        aiInput.setBackground(roundBg(cPill, RADIUS_INPUT));
        aiInput.setPadding(dp(20), dp(14), dp(20), dp(14));
        aiInput.setLayoutParams(new LinearLayout.LayoutParams(0,
                LinearLayout.LayoutParams.WRAP_CONTENT, 1f));
        inputRow.addView(aiInput);
        Button send = new Button(this);
        send.setText("发送");
        send.setTextSize(SP_BODY);
        send.setTextColor(Color.WHITE);
        send.setBackground(roundBg(GREEN, RADIUS_BTN));
        LinearLayout.LayoutParams slp = new LinearLayout.LayoutParams(dp(76), dp(52));
        slp.leftMargin = dp(10);
        send.setLayoutParams(slp);
        send.setOnClickListener(v -> {
            String q = aiInput.getText().toString().trim();
            if (q.isEmpty()) return;
            aiInput.setText("");
            askAi(q);
        });
        inputRow.addView(send);
        page.addView(inputRow);

        addAiBubble("你好，我是家庭 AI 助手。没网也能用：问我怎么连接小主机、"
                + "刷系统、加家人，或者让我算个数、讲个笑话。", false);
        return page;
    }

    protected void refreshAiStatus() {
        if (aiStatusView == null) return;
        String url = pref(KEY_AI_URL);
        if (url.isEmpty()) {
            aiStatusView.setText("离线模式 · 本地回答，不联网");
        } else if (isInsecurePublicHttp(url) && !pref(KEY_AI_KEY).isEmpty()) {
            aiStatusView.setText("在线接口是 http 明文且填了 Key，已拒绝发送 Key；"
                    + "请改 https 地址（当前用离线回答）");
        } else {
            aiStatusView.setText("在线模式 · 已配置接口，失败自动离线回答");
        }
    }

    /**
     * 是否 http 明文且目标不是局域网/本机/组网地址。
     * 这种地址发 API Key 等于明文广播 Key，必须拒绝；
     * 局域网/本机/tailnet 的 http（如自建本地模型）允许。
     */
    protected boolean isInsecurePublicHttp(String rawUrl) {
        try {
            String raw = rawUrl.trim();
            // 没写 scheme 的地址按 http 明文看待，保存时提示改 https
            if (!raw.contains("://")) raw = "http://" + raw;
            URL u = new URL(raw);
            if (!"http".equalsIgnoreCase(u.getProtocol())) return false;
            String host = u.getHost() == null ? ""
                    : u.getHost().toLowerCase(Locale.ROOT);
            if (host.isEmpty()) return true;
            if (host.equals("localhost") || host.endsWith(".local")
                    || host.endsWith(".ts.net") || !host.contains(".")
                    || host.equals("::1") || host.startsWith("fd7a:115c:a1e0:")) {
                return false;
            }
            String[] parts = host.split("\\.");
            if (parts.length == 4 && host.matches("[0-9.]+")) {
                int a = Integer.parseInt(parts[0]);
                int b = Integer.parseInt(parts[1]);
                boolean priv = a == 10 || a == 127
                        || (a == 172 && b >= 16 && b <= 31)
                        || (a == 192 && b == 168)
                        || (a == 100 && b >= 64 && b <= 127)   // tailnet
                        || (a == 169 && b == 254);
                return !priv;
            }
            return true; // 公网域名 + http
        } catch (Exception e) {
            return false; // 地址本身不合法时由请求失败回退离线，不在此误判
        }
    }

    protected void addAiBubble(String body, boolean mine) {
        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setGravity(mine ? Gravity.END : Gravity.START);
        row.setPadding(0, dp(5), 0, dp(5));
        if (!mine) {
            TextView av = avatarView("AI", 38);
            LinearLayout.LayoutParams alp = new LinearLayout.LayoutParams(dp(38), dp(38));
            alp.rightMargin = dp(8);
            av.setLayoutParams(alp);
            row.addView(av);
        }
        TextView bubble = text(body, SP_BODY, cText, false);
        bubble.setBackground(roundBg(mine ? cBubbleMine : cBubbleOther, RADIUS_BUBBLE));
        bubble.setPadding(dp(18), dp(13), dp(18), dp(13));
        bubble.setMaxWidth((int) (getResources().getDisplayMetrics().widthPixels * 0.72f));
        bubble.setOnLongClickListener(v -> {
            android.content.ClipboardManager cm = (android.content.ClipboardManager)
                    getSystemService(CLIPBOARD_SERVICE);
            if (cm != null) {
                cm.setPrimaryClip(android.content.ClipData.newPlainText("ai", body));
                Toast.makeText(this, "已复制", Toast.LENGTH_SHORT).show();
            }
            return true;
        });
        row.addView(bubble);
        aiMsgList.addView(row);
        aiScroll.post(() -> aiScroll.fullScroll(View.FOCUS_DOWN));
    }

    protected void askAi(String question) {
        if (question == null || aiMsgList == null) return;
        if (aiBusy) {
            Toast.makeText(this, "AI 正在回答，稍等一下", Toast.LENGTH_SHORT).show();
            return;
        }
        addAiBubble(question, true);
        String url = pref(KEY_AI_URL);
        if (url.isEmpty()) {
            addAiBubble(offlineAnswer(question), false);
            return;
        }
        aiBusy = true;
        addAiBubble("思考中…", false);
        final int thinkingIdx = aiMsgList.getChildCount() - 1;
        ioExecute(() -> {
            String answer;
            try {
                answer = onlineAnswer(url, question);
            } catch (IllegalArgumentException e) {
                // http 明文发 Key 被拒等明确原因，如实告诉用户
                answer = offlineAnswer(question) + "\n\n（" + e.getMessage() + "）";
            } catch (Exception e) {
                answer = offlineAnswer(question) + "\n\n（在线接口没连上，已用离线回答）";
            }
            final String a = answer;
            handler.post(() -> {
                aiBusy = false;
                if (thinkingIdx < aiMsgList.getChildCount()) {
                    aiMsgList.removeViewAt(thinkingIdx);
                }
                addAiBubble(a, false);
            });
        });
    }

    /** OpenAI 兼容接口：POST {url}/chat/completions。 */
    protected String onlineAnswer(String baseUrl, String question) throws Exception {
        String url = baseUrl.trim();
        if (!url.contains("://")) url = "https://" + url; // 旧存量无 scheme 按 https
        // 发送前最后一道闸：http 明文 + 非局域网地址绝不带 Key 发出
        if (isInsecurePublicHttp(url) && !pref(KEY_AI_KEY).isEmpty()) {
            throw new IllegalArgumentException(
                    "在线接口是 http 明文地址，为防 API Key 泄露已拒绝发送，"
                            + "请在 AI 设置改成 https 地址，已用离线回答");
        }
        while (url.endsWith("/")) url = url.substring(0, url.length() - 1);
        if (!url.endsWith("/chat/completions")) url = url + "/chat/completions";
        JSONObject body = new JSONObject();
        String model = pref(KEY_AI_MODEL);
        body.put("model", model.isEmpty() ? "gpt-4o-mini" : model);
        JSONArray msgs = new JSONArray();
        msgs.put(new JSONObject().put("role", "system")
                .put("content", "你是家庭 NAS 助手的 AI，用简体中文简短回答。"));
        msgs.put(new JSONObject().put("role", "user").put("content", question));
        body.put("messages", msgs);
        HttpURLConnection c = (HttpURLConnection) new URL(url).openConnection();
        try {
            c.setConnectTimeout(8000);
            c.setReadTimeout(30000);
            c.setRequestMethod("POST");
            c.setDoOutput(true);
            c.setRequestProperty("Content-Type", "application/json");
            String key = pref(KEY_AI_KEY);
            if (!key.isEmpty()) c.setRequestProperty("Authorization", "Bearer " + key);
            try (OutputStream os = c.getOutputStream()) {
                os.write(body.toString().getBytes(StandardCharsets.UTF_8));
            }
            int code = c.getResponseCode();
            java.io.InputStream in = code >= 200 && code < 300
                    ? c.getInputStream() : c.getErrorStream();
            String resp = in == null ? ""
                    : new String(readAllBytesCompat(in), StandardCharsets.UTF_8);
            if (code < 200 || code >= 300) throw new Exception("http " + code);
            JSONObject j = new JSONObject(resp);
            String content = j.getJSONArray("choices").getJSONObject(0)
                    .getJSONObject("message").getString("content").trim();
            if (content.isEmpty()) throw new Exception("empty answer");
            return content;
        } finally {
            c.disconnect();
        }
    }

    protected void showAiConfig() {
        LinearLayout box = new LinearLayout(this);
        box.setOrientation(LinearLayout.VERTICAL);
        box.setPadding(dp(20), dp(8), dp(20), 0);
        box.addView(text("不填就是离线模式。填了走在线接口（OpenAI 兼容），"
                + "Key 只存在这台手机上。", 14, cSub, false));
        box.addView(text("接口地址请用 https；http 明文的公网地址不会发送 API Key"
                + "（局域网/本机自建接口可用 http）。", 13, cSub, false));
        EditText urlIn = aiConfigInput(box, "接口地址，如 https://api.example.com/v1",
                pref(KEY_AI_URL), false);
        EditText keyIn = aiConfigInput(box, "API Key（可空）", pref(KEY_AI_KEY), true);
        EditText modelIn = aiConfigInput(box, "模型名，如 gpt-4o-mini",
                pref(KEY_AI_MODEL), false);
        new AlertDialog.Builder(this)
                .setTitle("AI 设置")
                .setView(box)
                .setPositiveButton("保存", (d, w) -> {
                    String url = urlIn.getText().toString().trim();
                    String key = keyIn.getText().toString().trim();
                    String model = modelIn.getText().toString().trim();
                    if (!url.isEmpty() && !url.contains("://")) {
                        // 没写 scheme：提示补 https://，不默默按 http 明文保存
                        new AlertDialog.Builder(this)
                                .setTitle("接口地址没写 https://")
                                .setMessage("你填的地址没有 https:// 开头。"
                                        + "补上后按 https://"
                                        + url + " 保存吗？\n\n"
                                        + "如果是局域网自建接口要用 http，"
                                        + "请返回把 http:// 写全再保存。")
                                .setNegativeButton("返回修改", null)
                                .setPositiveButton("补上 https:// 保存",
                                        (d2, w2) -> confirmSaveAiConfig(
                                                "https://" + url, key, model))
                                .show();
                        return;
                    }
                    confirmSaveAiConfig(url, key, model);
                })
                .setNeutralButton("清除（离线）", (d, w) -> {
                    getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                            .remove(KEY_AI_URL).remove(KEY_AI_KEY)
                            .remove(KEY_AI_MODEL).apply();
                    refreshAiStatus();
                    Toast.makeText(this, "已切回离线模式", Toast.LENGTH_SHORT).show();
                })
                .setNegativeButton("取消", null)
                .show();
    }

    /** 保存 AI 配置前的明文检查（scheme 已在保存入口处理）。 */
    protected void confirmSaveAiConfig(String url, String key, String model) {
        if (!url.isEmpty() && isInsecurePublicHttp(url)
                && !key.isEmpty()) {
            // 拒绝保存这种组合，避免 Key 被明文发到公网
            new AlertDialog.Builder(this)
                    .setTitle("不能这样保存")
                    .setMessage("接口地址是 http 明文的公网地址，"
                            + "填了 API Key 会明文泄露。\n\n"
                            + "请改成 https 地址再保存；"
                            + "或清空 Key（问题内容仍会明文发送）。"
                            + "\n\n本次没有保存。")
                    .setPositiveButton("知道了", null)
                    .show();
            return;
        }
        if (!url.isEmpty() && isInsecurePublicHttp(url)) {
            new AlertDialog.Builder(this)
                    .setTitle("http 明文接口")
                    .setMessage("这个地址是 http 明文，提问内容会"
                            + "明文发送（未填 Key）。确定保存吗？")
                    .setNegativeButton("取消", null)
                    .setPositiveButton("仍要保存",
                            (d2, w2) -> saveAiConfig(url, key, model))
                    .show();
            return;
        }
        saveAiConfig(url, key, model);
    }

    protected void saveAiConfig(String url, String key, String model) {
        SharedPreferences.Editor e =
                getSharedPreferences(PREFS, MODE_PRIVATE).edit();
        e.putString(KEY_AI_URL, url);
        putSecret(e, KEY_AI_KEY, key);
        e.putString(KEY_AI_MODEL, model);
        e.apply();
        refreshAiStatus();
        Toast.makeText(this, "已保存", Toast.LENGTH_SHORT).show();
    }

    protected EditText aiConfigInput(LinearLayout box, String hint,
                                     String value, boolean secret) {
        EditText in = new EditText(this);
        in.setHint(hint);
        in.setText(value);
        in.setTextSize(15);
        in.setSingleLine(true);
        if (secret) {
            in.setInputType(InputType.TYPE_CLASS_TEXT
                    | InputType.TYPE_TEXT_VARIATION_PASSWORD);
        }
        in.setBackground(roundBg(cPill, RADIUS_INPUT));
        in.setPadding(dp(20), dp(14), dp(20), dp(14));
        LinearLayout.LayoutParams lp = matchWrap(12);
        in.setLayoutParams(lp);
        box.addView(in);
        return in;
    }

    // ---------- 离线规则问答 ----------

    protected String offlineAnswer(String raw) {
        String q = raw.trim();
        String s = q.toLowerCase(Locale.ROOT);

        Matcher nameM = Pattern.compile("我叫(.{1,12})").matcher(q);
        if (nameM.find() && !q.contains("什么")) {
            String name = nameM.group(1).replaceAll("[，。！？].*$", "").trim();
            if (!name.isEmpty()) {
                getSharedPreferences(PREFS, MODE_PRIVATE).edit()
                        .putString(KEY_AI_NAME, name).apply();
                return "记住了，你叫" + name + "。";
            }
        }
        if (containsAny(s, "我叫什么", "我的名字")) {
            String name = pref(KEY_AI_NAME);
            return name.isEmpty() ? "你还没告诉我名字，说一句“我叫某某”我就记住。"
                    : "你叫" + name + "。";
        }
        if (containsAny(s, "几点", "时间", "日期", "几号", "星期")) {
            return "现在是 " + new SimpleDateFormat("yyyy年M月d日 EEEE HH:mm",
                    Locale.CHINA).format(new Date()) + "。";
        }
        String calc = tryCalc(q);
        if (calc != null) return calc;
        if (containsAny(s, "笑话")) {
            String[] jokes = {
                    "为什么小主机从不吵架？因为它内存大，什么都装得下。",
                    "WiFi 和路由器分手了，因为连接不稳定。",
                    "程序员去买菜，老婆说买一个西瓜，如果看到西红柿就买两个。他买了两个西瓜。"};
            return jokes[(int) (System.currentTimeMillis() / 1000 % jokes.length)];
        }
        if (containsAny(s, "天气")) {
            return "离线模式查不了实时天气。连上网后在 AI 设置里填接口，"
                    + "或者看手机自带天气。";
        }
        if (containsAny(s, "你好", "您好", "hello", "hi")) {
            String name = pref(KEY_AI_NAME);
            return "你好" + (name.isEmpty() ? "" : "，" + name)
                    + "！有什么可以帮你？";
        }
        if (containsAny(s, "你能做什么", "有什么功能", "帮助", "help")) {
            return "离线时我能：\n· 回答小主机连接、刷系统、加家人等问题\n"
                    + "· 报时间日期、做简单计算（比如 128*36）\n"
                    + "· 记住你的名字、讲笑话\n"
                    + "在右上角 AI 设置填在线接口后，还能聊更复杂的问题。";
        }
        if (containsAny(s, "连接小主机", "连不上", "找不到小主机", "自动查找")) {
            return "手机和小主机连同一个 WiFi，去「设置」点「自动查找小主机」，"
                    + "找到后核对名字和 IP 再确认。找不到就检查：小主机开机没、"
                    + "路由器有没有开 AP 隔离、是不是连了访客 WiFi。";
        }
        if (containsAny(s, "刷系统", "刷机", "debian", "装系统")) {
            return "小主机先插网线、接电视或显示器，双击安装助手 exe，"
                    + "把配对码发给客服。客服检测硬件后会弹窗让你确认，"
                    + "红色危险弹窗要勾选备份确认。刷机会清盘，先备份重要文件。";
        }
        if (containsAny(s, "tailscale", "机密", "组网", "外网", "远程访问", "hc2", "授权码")) {
            return "组网要自己注册：去 tailscale.com 注册，后台 Settings → Keys "
                    + "生成机密（建议勾 Reusable），或生成 HC2: 授权码，"
                    + "粘贴到「设置 → 高级（组网自配）」同一个输入框，下方会显示识别结果；"
                    + "手机组网点“保存到本机”，小主机组网点“下发到小主机”。"
                    + "HC2 多为一次性码，只能用在一台设备。机密不要发给任何人，包括客服。";
        }
        if (containsAny(s, "加家人", "邀请", "加入家庭", "联系人")) {
            return "先在设置里连上小主机并加入家庭，家人手机装同一个 App、"
                    + "连同一 WiFi 加入后，就会出现在「家庭」联系人里，"
                    + "多人视频聊天还在开发中，先用文字/语音消息。";
        }
        if (containsAny(s, "视频", "通话", "语音聊天")) {
            return "语音/视频通话还在开发中（现在点开只是通话界面预览，"
                    + "还不能真正通话，WebRTC 后续接入）。先用聊天页长按录音发语音消息，"
                    + "或点「＋」发图片/文件。";
        }
        if (containsAny(s, "文件", "照片", "备份", "存储", "硬盘")) {
            return "聊天里点「＋」能发图片和文件，会汇总到「文件」页。"
                    + "重要照片建议再备份一份到移动硬盘，别只存一台小主机。";
        }
        if (containsAny(s, "密码", "忘了")) {
            return "家庭聊天不用密码，靠加入家庭的令牌。Tailscale 机密忘了就去"
                    + "官网后台重新生成一个，再到「设置 → 高级（组网自配）」更新。";
        }
        if (containsAny(s, "谢谢")) return "不客气，有事随时问我。";
        if (containsAny(s, "再见", "拜拜")) return "再见，记得小主机别断电哦。";
        return "这个问题离线答不上来。你可以问我连接小主机、刷系统、加家人、"
                + "时间、计算这类问题；或者在右上角 AI 设置填在线接口，"
                + "就能聊更复杂的了。";
    }

    protected boolean containsAny(String s, String... keys) {
        for (String k : keys) if (s.contains(k)) return true;
        return false;
    }

    /** 简单四则运算：只认数字和 + - * / ( ) %，其余不算。 */
    protected String tryCalc(String q) {
        if (q == null || q.length() > 100) return null; // 防超长表达式递归爆栈
        String expr = q.replaceAll("[=＝？?。\\s]", "")
                .replace("×", "*").replace("÷", "/")
                .replace("加", "+").replace("减", "-")
                .replace("乘", "*").replace("除以", "/");
        if (!expr.matches("[0-9+\\-*/().%]+")
                || !expr.matches(".*[0-9].*[+\\-*/%].*[0-9].*")) {
            return null;
        }
        try {
            double v = new CalcParser(expr).parse();
            if (Double.isNaN(v) || Double.isInfinite(v)) return "这个算式没法算（可能除以了 0）。";
            String out = v == Math.floor(v) && Math.abs(v) < 1e15
                    ? String.valueOf((long) v)
                    : String.format(Locale.ROOT, "%.6f", v).replaceAll("0+$", "")
                            .replaceAll("\\.$", "");
            return expr + " = " + out;
        } catch (Exception e) {
            return null;
        }
    }

    protected static class CalcParser {
        private final String s;
        private int pos;
        CalcParser(String s) { this.s = s; }
        double parse() {
            double v = expr();
            if (pos != s.length()) throw new IllegalArgumentException("bad");
            return v;
        }
        private double expr() {
            double v = term();
            while (pos < s.length() && (s.charAt(pos) == '+' || s.charAt(pos) == '-')) {
                char op = s.charAt(pos++);
                double r = term();
                v = op == '+' ? v + r : v - r;
            }
            return v;
        }
        private double term() {
            double v = factor();
            while (pos < s.length() && (s.charAt(pos) == '*'
                    || s.charAt(pos) == '/' || s.charAt(pos) == '%')) {
                char op = s.charAt(pos++);
                double r = factor();
                v = op == '*' ? v * r : op == '/' ? v / r : v % r;
            }
            return v;
        }
        private double factor() {
            if (pos < s.length() && s.charAt(pos) == '(') {
                pos++;
                double v = expr();
                if (pos >= s.length() || s.charAt(pos) != ')') {
                    throw new IllegalArgumentException("bad");
                }
                pos++;
                return v;
            }
            if (pos < s.length() && s.charAt(pos) == '-') { pos++; return -factor(); }
            int start = pos;
            while (pos < s.length()
                    && (Character.isDigit(s.charAt(pos)) || s.charAt(pos) == '.')) pos++;
            if (start == pos) throw new IllegalArgumentException("bad");
            return Double.parseDouble(s.substring(start, pos));
        }
    }
}
