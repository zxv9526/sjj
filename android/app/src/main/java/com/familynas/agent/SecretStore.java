package com.familynas.agent;

import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;
import android.util.Base64;

import java.nio.charset.StandardCharsets;
import java.security.KeyStore;

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;

/**
 * 令牌加密存储（无 androidx 依赖，只用框架 AndroidKeyStore，minSdk 26 可用）。
 *
 * 密钥在 Keystore 里生成、不可导出；SharedPreferences 里只存
 * "v1:<base64 IV>:<base64 密文>"（AES-256-GCM，每次随机 IV）。
 * 不要求锁屏认证（setUserAuthenticationRequired 不开），否则后台轮询
 * 读令牌会失败；代价是已解锁的设备上本应用进程仍可解密——防的是
 * SharedPreferences 文件被拷走/备份泄露，不是防已解锁设备。
 *
 * 旧版本明文值由 AppBase.pref() 读到时自动迁移加密；加密失败时
 * 调用方回退明文（保持旧行为可用），解密失败返回空串迫使用户重新加入，
 * 绝不把密文当令牌发出去。
 */
final class SecretStore {
    private static final String KEY_ALIAS = "family_nas_secret_key";
    private static final String PREFIX = "v1:";
    private static final String TRANSFORMATION = "AES/GCM/NoPadding";

    private SecretStore() {}

    static boolean isEncrypted(String stored) {
        return stored != null && stored.startsWith(PREFIX);
    }

    /** 加密；失败抛异常由调用方决定回退策略。空串原样返回。 */
    static String encrypt(String plain) throws Exception {
        if (plain == null || plain.isEmpty()) return "";
        Cipher cipher = Cipher.getInstance(TRANSFORMATION);
        cipher.init(Cipher.ENCRYPT_MODE, getOrCreateKey());
        byte[] iv = cipher.getIV();
        byte[] ct = cipher.doFinal(plain.getBytes(StandardCharsets.UTF_8));
        return PREFIX
                + Base64.encodeToString(iv, Base64.NO_WRAP) + ":"
                + Base64.encodeToString(ct, Base64.NO_WRAP);
    }

    /** 解密；非本格式或解密失败返回空串（不抛、不回吐密文）。 */
    static String decrypt(String stored) {
        if (!isEncrypted(stored)) return "";
        try {
            String[] parts = stored.substring(PREFIX.length()).split(":", 2);
            if (parts.length != 2) return "";
            byte[] iv = Base64.decode(parts[0], Base64.NO_WRAP);
            byte[] ct = Base64.decode(parts[1], Base64.NO_WRAP);
            Cipher cipher = Cipher.getInstance(TRANSFORMATION);
            cipher.init(Cipher.DECRYPT_MODE, getOrCreateKey(),
                    new GCMParameterSpec(128, iv));
            return new String(cipher.doFinal(ct), StandardCharsets.UTF_8);
        } catch (Exception e) {
            return "";
        }
    }

    private static synchronized SecretKey getOrCreateKey() throws Exception {
        KeyStore ks = KeyStore.getInstance("AndroidKeyStore");
        ks.load(null);
        java.security.Key existing = ks.getKey(KEY_ALIAS, null);
        if (existing instanceof SecretKey) return (SecretKey) existing;
        KeyGenerator gen = KeyGenerator.getInstance(
                KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore");
        gen.init(new KeyGenParameterSpec.Builder(KEY_ALIAS,
                KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                .setKeySize(256)
                .build());
        return gen.generateKey();
    }
}
