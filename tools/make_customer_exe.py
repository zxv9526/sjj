#!/usr/bin/env python3
"""已下线：组网机密改为构建时注入 exe（TS_AUTHKEY），不再用 HC2 尾部嵌入。
保留仅供考古，默认拒绝运行，加 --force-legacy 才执行旧逻辑。
生成客户专属 exe：把 HC2 激活码嵌进 exe 尾部，客户双击即可，不用复制粘贴。

用法:
  python3 make_customer_exe.py family-nas-agent.exe "HC2:..." 客户名.exe
  python3 make_customer_exe.py phone-root-agent.exe "HC2:..." 客户名.exe
  python3 make_customer_exe.py 源exe "HC2:..." 客户名.exe phone-root   # 手动指定类型

类型默认按源文件名判断：含 phone-root 用刷机版标记，否则用 NAS 版标记。
也可第 4 个参数传 nas / phone-root 强制指定。
若为 phone-root 且源 exe 同目录存在 tools/ 文件夹，会自动额外打包
<客户名>.zip（内含专属 exe + tools/ 里的 adb/fastboot），方便直接发给客户解压运行。
"""
import os
import sys
import zipfile

MARKERS = {
    "nas": b"\nFAMILY_NAS_ACTIVATION:",
    "phone-root": b"\nPHONE_ROOT_ACTIVATION:",
}


def pack_phone_root_zip(src_exe, dst_exe):
    tools_dir = os.path.join(os.path.dirname(os.path.abspath(src_exe)), "tools")
    if not os.path.isdir(tools_dir):
        return None
    zip_path = os.path.splitext(dst_exe)[0] + ".zip"
    with zipfile.ZipFile(zip_path, "w", compression=zipfile.ZIP_DEFLATED) as zf:
        zf.write(dst_exe, os.path.basename(dst_exe))
        for root, _, files in os.walk(tools_dir):
            for name in files:
                full = os.path.join(root, name)
                rel = os.path.relpath(full, os.path.dirname(tools_dir))
                zf.write(full, rel)
    return zip_path


def main():
    import sys as _sys
    if '--force-legacy' not in _sys.argv:
        print('已下线：机密构建注入 exe，不再生成 HC2 专属 exe。确需旧流程加 --force-legacy')
        return
    _sys.argv.remove('--force-legacy')
    if len(sys.argv) not in (4, 5):
        print(__doc__)
        sys.exit(1)
    src, code, dst = sys.argv[1], sys.argv[2].strip(), sys.argv[3]
    if not code.startswith("HC2:"):
        print("激活码应以 HC2: 开头")
        sys.exit(1)
    kind = sys.argv[4] if len(sys.argv) == 5 else (
        "phone-root" if "phone-root" in src.lower() else "nas")
    if kind not in MARKERS:
        print("类型应为 nas 或 phone-root")
        sys.exit(1)
    with open(src, "rb") as f:
        data = f.read()
    # 去掉旧的嵌入码（两种标记都清，避免残留错标记）
    cut = len(data)
    for marker in MARKERS.values():
        idx = data.rfind(marker)
        if idx > 0:
            cut = min(cut, idx)
    data = data[:cut]
    dst_dir = os.path.dirname(os.path.abspath(dst))
    if dst_dir:
        os.makedirs(dst_dir, exist_ok=True)
    with open(dst, "wb") as f:
        f.write(data + MARKERS[kind] + code.encode())
    print(f"已生成 {dst}（{kind}），客户双击即可自动连接")
    if kind == "phone-root":
        zip_path = pack_phone_root_zip(src, dst)
        if zip_path:
            print(f"检测到 tools/ 目录，已同步打包 {zip_path}（可直接发给客户解压运行）")


if __name__ == "__main__":
    main()
