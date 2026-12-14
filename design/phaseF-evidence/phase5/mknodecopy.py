import json
import re

import yaml

src = "/home/lnb/Desktop/HA/rw/Avalon/deploy-manifest.yaml"
dst = "/tmp/phaseT6/avalon.node.yaml"
text = open(src, encoding="utf-8").read()

header = """# 节点副本（生产 hasd :2700 装载用）
# 正文源：rw/Avalon 仓内 deploy-manifest.yaml（单一事实源），由第五段 T6（2026-12-14）
# 按 @ 2b7d81b「部署清单冒烟口径改为在位形态：helper-attached」重导入。
# 与仓内正文的唯一差异：service_version 保留节点在位值 "90751f9"（仓内为 "unknown"，
# 表达“仓内无权威版本来源”），口径沿续第三段 T2（直接写盘
# imported-manifests/<project>.yaml）。其余 facts 与仓内逐字一致。
"""
old_note = '# 未知：仓库无版本 tag，代码无自报版本常量/端点。\nservice_version: "unknown"'
new_note = '# 节点在位值（第三段 T2 起重导入即保留）；本单元产物由作者本地 go build 产出、\n# 非 grail 流水线，仓内正文写 unknown 表达无权威来源。真实在位版本由 /deploy/status 承载。\nservice_version: "90751f9"'
assert old_note in text, "service_version 声明块未命中"
text = text.replace(old_note, new_note, 1)
text = header + text

open(dst, "w", encoding="utf-8").write(text)
m = yaml.safe_load(open(dst, encoding="utf-8"))
repo = yaml.safe_load(open(src, encoding="utf-8"))
print("written", dst, "bytes", len(text.encode()))
print("service_version=", m["service_version"], "| project=", m["project"], "| artifact_source=", m["artifact_source"])
print("smoke=", json.dumps(m["facts"]["smoke"], ensure_ascii=False))
print("facts 差异键=", [k for k in repo["facts"] if repo["facts"][k] != m["facts"][k]])
print("顶层差异=", [k for k in repo if repo[k] != m[k]])
