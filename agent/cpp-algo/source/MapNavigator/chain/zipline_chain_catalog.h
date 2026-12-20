#pragma once

#include <optional>
#include <string>
#include <vector>

#include "../../Zipline/ZiplineFrames.h"
#include "../../Zipline/ZiplineStore.h"
#include "../navi_domain_types.h"
#include "zipline_chain_types.h"

namespace mapnavigator::chain
{

// 链数据与塔数据的联合视图。加载后不再变, 由调用方按需持有。
struct ChainCatalog
{
    zipline::ZiplineFrames frames;
    zipline::ZiplineStore store;
    // 按 map_id 过滤后的塔, 保持文件里的原始顺序
    std::vector<zipline::ZiplineMark> marks;
    std::string map_id;
    // 世界坐标 -> navmesh 像素的仿射, 来自 frames 里 map_id 匹配的那一帧
    const zipline::ZiplineFrame* frame = nullptr;
};

// 门禁的两端锚点。都从同一个目的地路线节点里读:
//   链首 = 第一个 NAVMESH (走到塔下)
//   链尾 = 最后一个 INTERACT (交货)
struct GateAnchors
{
    WorldPointPx head;
    WorldPointPx tail;
    std::string node;
};

// 读塔数据与标定。任一缺失或格式不对都返回 nullopt 并写 error。
std::optional<ChainCatalog> LoadCatalog(const std::string& map_id, std::string* error);

// 读链文件并按门禁逐条校验。不合格的链会被剔除并记进 rejected,
// 而不是让整个模块失败 —— 一条链坏了不该拖垮其他链。
bool LoadChains(
    const ChainCatalog& catalog,
    std::vector<ChainDef>* chains,
    std::vector<ChainReject>* rejected,
    std::string* error);

// 从已解析的路线里读门禁锚点。缺 NAVMESH 或 INTERACT 都返回 false。
bool ReadGateAnchors(const std::vector<Waypoint>& path, GateAnchors* anchors, std::string* error);

// 按门禁挑链: 链首贴近路线起点, 链尾贴近交货点。两端都过才算命中。
bool MatchChainStrict(
    const ChainCatalog& catalog,
    const std::vector<ChainDef>& chains,
    const GateAnchors& anchors,
    ChainMatch* match);

} // namespace mapnavigator::chain
