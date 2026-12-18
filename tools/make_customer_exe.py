#!/usr/bin/env python3
"""生成客户专属 exe：把 HC2 激活码嵌进 exe 尾部，客户双击即可，不用复制粘贴。

用法:
  python3 make_customer_exe.py family-nas-agent.exe "HC2:..." 客户名.exe
"""
import sys

def main():
    if len(sys.argv) != 4:
        print(__doc__)
        sys.exit(1)
    src, code, dst = sys.argv[1], sys.argv[2].strip(), sys.argv[3]
    if not code.startswith("HC2:"):
        print("激活码应以 HC2: 开头")
        sys.exit(1)
    data = open(src, "rb").read()
    marker = b"\nFAMILY_NAS_ACTIVATION:"
    # 去掉旧的嵌入码（如果有）
    idx = data.rfind(marker)
    if idx > 0:
        data = data[:idx]
    open(dst, "wb").write(data + marker + code.encode())
    print(f"已生成 {dst}，客户双击即可自动连接")

if __name__ == "__main__":
    main()
