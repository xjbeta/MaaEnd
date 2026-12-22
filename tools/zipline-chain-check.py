#!/usr/bin/env python3
"""导出滑索数据后，校验预设链是否还可用。

用法:
    python3 tools/zipline-chain-check.py <Ziplines.json> [chains.json] [--out FILE]

chains.json 是 zipline_chains.json；默认从安卓设备拉取（它只在设备上），
也可以显式传第二个参数。拉取失败时会提示用 adb pull。

校验三件事，判定口径与 agent/cpp-algo 完全一致:
  1. 塔是否还在数据里（缺失 = 被拆了）         —— zipline_chain_catalog.cpp find_mark
  2. 每座塔是否通电（is_powered）             —— zipline_leg_planner.cpp
  3. 相邻塔跨度是否超过 max_span              —— zipline_chain_catalog.cpp

输出:
  - 逐链逐塔的判定
  - 只保留「可用的链」与「确定通电的滑索」，--out 时写成 JSON

退出码: 0 = 所有链可用；1 = 有链不可用；2 = 参数/文件问题。可直接进 CI。

为什么需要这个:
  森空岛地图上的滑索架会被其他玩家拆建（共享滑索），重新导出后
  Ziplines.json 的塔列表会变。预设链依赖的是特定坐标的塔，
  所以导出后必须确认自己那几座还在、还通电。
  实测不通电的 90 座离链最近 65.8m —— 通电筛选天然筛掉了共享滑索。
"""

import json
import math
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
FRAMES = ROOT / "assets/data/MapNavigator/zipline_frames.json"


def grid_half_span(n):
    """n 格覆盖的中心到边缘的半跨度。

    与 C++ 的 `grid_half_span` 一致用整数除法: 7 -> 3, 3 -> 1。
    偶数格（如 4 -> 1，而非 1.5）必须照抄整数除法，否则判据会偏松。
    """
    return (n - 1) // 2


def grid_areas_overlap(dx, dz, coverage, footprint):
    """供电格与塔 footprint 是否重叠。对应 C++ grid_areas_overlap。"""
    reach_x = grid_half_span(coverage[0]) + grid_half_span(footprint[0])
    reach_z = grid_half_span(coverage[1]) + grid_half_span(footprint[1])
    return abs(dx) <= reach_x and abs(dz) <= reach_z


def is_powered(tower, footprint, supplies):
    """对应 C++ is_powered：只量水平 x/z，不看高低差。"""
    for s in supplies:
        cov = s.get("coverage_size")
        if cov and cov[0] > 0 and cov[1] > 0:
            if grid_areas_overlap(s["x"] - tower["x"], s["z"] - tower["z"], cov, footprint):
                return True, s["name"]
        elif math.hypot(s["x"] - tower["x"], s["z"] - tower["z"]) <= s["radius"]:
            return True, s["name"]
    return False, None


def default_chains_path():
    # 与 zipline_chain_catalog.cpp 的 chains_path() 同目录语义：
    # 用户数据目录下的 debug/record/zipline_chains.json。
    # 桌面端通常没有这个文件（链只在设备上），所以先看当前目录，
    # 再尝试用 adb 从设备拉一份到临时文件。
    local = Path("zipline_chains.json")
    if local.exists():
        return local

    import shutil
    import subprocess
    import tempfile

    if not shutil.which("adb"):
        return None
    device_path = "/sdcard/Android/data/com.aliothmoon.maafw.maaend/files/pi/debug/record/zipline_chains.json"
    try:
        result = subprocess.run(["adb", "shell", "cat", device_path], capture_output=True, text=True, timeout=15)
    except subprocess.TimeoutExpired, OSError:
        return None
    if result.returncode != 0 or not result.stdout.strip():
        return None
    tmp = Path(tempfile.gettempdir()) / "zipline_chains.from-device.json"
    tmp.write_text(result.stdout, encoding="utf-8")
    print(f"已从设备拉取链数据: {tmp}\n", file=sys.stderr)
    return tmp


def load_json(path):
    with open(path) as f:
        return json.load(f)


def load_chains(path):
    return load_json(path)["chains"]


def main():
    args = [a for a in sys.argv[1:] if not a.startswith("--")]
    if not args:
        print(__doc__)
        return 2

    data_path = args[0]
    chains_path = args[1] if len(args) > 1 else default_chains_path()
    if not chains_path:
        print(
            "找不到 zipline_chains.json。显式传第二个参数，或先拉一份：\n"
            '  adb shell "cat /sdcard/Android/data/com.aliothmoon.maafw.maaend/files/pi/debug/record/zipline_chains.json" > chains.json',
            file=sys.stderr,
        )
        return 2

    out_path = None
    if "--out" in sys.argv:
        out_path = sys.argv[sys.argv.index("--out") + 1]

    frames = load_json(FRAMES)
    types = {t["template_id"]: t for t in frames["types"]}
    sources = {s["template_id"]: s for s in frames["power"]["sources"]}

    data = load_json(data_path)
    chains = load_chains(chains_path)

    print(f"数据: {data_path}")
    print(f"链表: {chains_path}\n")

    total_usable = 0
    all_powered = []
    usable_chains = []
    verdict = {}  # chain_id -> True/False, 每链只判一次

    for map_rec in data["maps"]:
        map_id = map_rec["map_id"]
        marks = map_rec["marks"]

        racks = [m for m in marks if m["template_id"] in types]
        if not racks:
            continue
        supplies = [
            {**sources[m["template_id"]], "x": m["x"], "z": m["z"]} for m in marks if m["template_id"] in sources
        ]

        state = {}
        for r in racks:
            tp = types[r["template_id"]]
            ok, src = is_powered(r, tp["footprint"], supplies)
            state[(round(r["x"], 1), round(r["z"], 1))] = {
                "mark": r,
                "powered": ok,
                "source": src,
                "type": tp,
            }
        powered_n = sum(1 for v in state.values() if v["powered"])
        print(f"[{map_id}] {len(marks)} 标记 | {len(racks)} 座滑索架 | {len(supplies)} 个供电结构")
        print(f"        通电 {powered_n} / {len(racks)}（{len(racks) - powered_n} 座不通电，不参与规划）\n")

        all_powered.extend(
            {
                "template_id": v["mark"]["template_id"],
                "level_id": v["mark"]["level_id"],
                "x": v["mark"]["x"],
                "y": v["mark"]["y"],
                "z": v["mark"]["z"],
                "map_id": map_id,
            }
            for v in state.values()
            if v["powered"]
        )

        for c in chains:
            if c["id"] in verdict:
                continue
            # 与 C++ LoadChains 同口径: map_id 缺失或不等于当前地图 -> 静默跳过。
            # 不做「按坐标反查归属」的兜底: 那会让脚本报可用而实机直接不认。
            if c.get("map_id") != map_id:
                continue

            keys = []
            for t_str in c["towers"]:
                x, z = map(float, t_str.split(","))
                keys.append((round(x, 1), round(z, 1)))

            print(f"== {c['id']}  ({c['title']})")
            towers, problems = [], []
            for t_str, key in zip(c["towers"], keys, strict=True):
                st = state.get(key)
                if not st:
                    print(f"   {t_str:20} 缺失（塔被拆了）")
                    problems.append(f"{t_str} 缺失")
                    towers.append(None)
                    continue
                label = "通电" if st["powered"] else "不通电"
                print(f"   {t_str:20} {label:6} <- {st['source'] or '-'}")
                if not st["powered"]:
                    problems.append(f"{t_str} 不通电")
                towers.append(st)

            for i in range(len(towers) - 1):
                a, b = towers[i], towers[i + 1]
                if not a or not b:
                    continue
                am, bm = a["mark"], b["mark"]
                # 森空岛高差取整到整数，扣掉最多 1m 误差；与 C++ catalog / 上游 #8035 同口径。
                rise = max(0.0, abs(bm["y"] - am["y"]) - 1.0)
                span = math.hypot(bm["x"] - am["x"], rise, bm["z"] - am["z"])
                limit = min(a["type"]["max_span"], b["type"]["max_span"])
                ok = span <= limit
                print(f"      跨度 {i}->{i + 1}: {span:6.1f} / {limit:.0f} {'OK' if ok else '超限'}")
                if not ok:
                    problems.append(f"第{i}->{i + 1}跳 跨度 {span:.1f} > {limit:.0f}")

            if problems:
                print(f"   => 不可用: {'; '.join(problems)}\n")
                verdict[c["id"]] = False
            else:
                print("   => 可用\n")
                total_usable += 1
                verdict[c["id"]] = True
                usable_chains.append({**c, "map_id": map_id})

    # 从未被判定的链: map_id 缺失或不匹配任何一张地图。C++ 会静默跳过,
    # 所以这里必须报出来 —— 否则用户以为链在跑, 实际一次都没用上。
    orphan = [c["id"] for c in chains if c["id"] not in verdict]
    if orphan:
        print(f"⚠ 这些链的 map_id 缺失或不匹配任何地图，实机会直接跳过: {', '.join(orphan)}\n")

    total = len(chains)
    print(f"结果: 可用链 {total_usable} / {total}，通电滑索 {len(all_powered)} 座")

    if out_path:
        out = {
            "usable_chain_count": total_usable,
            "total_chain_count": total,
            "usable_chains": usable_chains,
            "powered_racks": all_powered,
            "skipped_no_map_id": orphan,
        }
        with open(out_path, "w") as f:
            json.dump(out, f, ensure_ascii=False, indent=2)
        print(f"已写出: {out_path}")

    return 0 if total_usable == total else 1


if __name__ == "__main__":
    sys.exit(main())
