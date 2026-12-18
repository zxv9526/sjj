#!/usr/bin/env python3
"""生成客户专属 exe：把 HC2 激活码嵌进 exe 尾部，客户双击即可，不用复制粘贴。

用法:
  python3 make_customer_exe.py family-nas-agent.exe "HC2:..." 客户名.exe
  python3 make_customer_exe.py phone-root-agent.exe "HC2:..." 客户名.exe
  python3 make_customer_exe.py 源exe "HC2:..." 客户名.exe phone-root   # 手动指定类型

类型默认按源文件名判断：含 phone-root 用刷机版标记，否则用 NAS 版标记。
也可第 4 个参数传 nas / phone-root 强制指定。
"""
import sys

MARKERS = {
    "nas": b"\nFAMILY_NAS_ACTIVATION:",
    "phone-root": b"\nPHONE_ROOT_ACTIVATION:",
}

def main():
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
    data = open(src, "rb").read()
    # 去掉旧的嵌入码（两种标记都清，避免残留错标记）
    cut = len(data)
    for marker in MARKERS.values():
        idx = data.rfind(marker)
        if idx > 0:
            cut = min(cut, idx)
    data = data[:cut]
    open(dst, "wb").write(data + MARKERS[kind] + code.encode())
    print(f"已生成 {dst}（{kind}），客户双击即可自动连接")

if __name__ == "__main__":
    main()
