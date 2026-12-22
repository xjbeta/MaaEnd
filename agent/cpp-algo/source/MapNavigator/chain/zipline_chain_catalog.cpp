#include "zipline_chain_catalog.h"

#include <algorithm>
#include <cmath>
#include <cstdio>
#include <string>

#include <meojson/json.hpp>

#include <MaaUtils/Logger.h>

#include "../sensing/pipeline_node_reader.h"
#include "../planning/navmesh_cache.h"

namespace mapnavigator::chain
{

namespace
{

// 链数据与塔数据同目录, 都在用户数据下
constexpr const char* kChainsFileName = "zipline_chains.json";

// 门禁阈值。实测送货1/送货2 的链首距塔下 7.4px、链尾距交货点 3.1~4.4px,
// 次近的交货点都在 98px 以上, 所以 30px 既有余量又不会认错。
constexpr double kGateTolerancePx = 30.0;

// 相邻塔的 3D 跨度余量。送货1 的 T11-T14 是 109.8m / 上限 110m, 只剩 0.2m,
// 所以这里不设百分比, 只用绝对余量: 超上限直接拒, 逼近上限打告警。
constexpr double kSpanWarnMarginWu = 5.0;

// 森空岛记录的两塔高差取整到整数, 与真实高差最多差 1m; 与上游 zipline_leg_planner 同口径。
constexpr double kRecordedRiseErrorWu = 1.0;

std::filesystem::path chains_path()
{
    return zipline::ZiplineStore::DefaultPath().parent_path() / kChainsFileName;
}

bool parse_tower_key(const std::string& key, double* x, double* z)
{
    const size_t comma = key.find(',');
    if (comma == std::string::npos) {
        return false;
    }
    try {
        size_t used = 0;
        *x = std::stod(key.substr(0, comma), &used);
        *z = std::stod(key.substr(comma + 1));
    }
    catch (...) {
        return false;
    }
    return true;
}

// 塔的稳定标识就是取整到一位小数的 x,z。森空岛存的是 .5 结尾的格心, 一位小数足够。
const zipline::ZiplineMark* find_mark(const std::vector<zipline::ZiplineMark>& marks, double x, double z)
{
    for (const zipline::ZiplineMark& mark : marks) {
        // 实测三条路线 12 根塔全部逐位命中, 所以不放容差: 留容差反而会掩盖坐标漂移
        if (std::abs(mark.x - x) < 1e-6 && std::abs(mark.z - z) < 1e-6) {
            return &mark;
        }
    }
    return nullptr;
}

} // namespace

std::optional<ChainCatalog> LoadCatalog(const std::string& map_id, std::string* error)
{
    const auto fail = [error](const std::string& why) -> std::optional<ChainCatalog> {
        if (error != nullptr) {
            *error = why;
        }
        return std::nullopt;
    };

    if (map_id.empty()) {
        return fail("map_id is empty");
    }

    ChainCatalog catalog;
    catalog.map_id = map_id;

    // 1. 塔数据
    const std::filesystem::path marks_path = zipline::ZiplineStore::DefaultPath();
    if (!catalog.store.load(marks_path)) {
        return fail("zipline store is corrupted: " + marks_path.string());
    }
    for (const zipline::ZiplineMapRecord& record : catalog.store.maps()) {
        if (record.map_id != map_id) {
            continue;
        }
        catalog.marks.insert(catalog.marks.end(), record.marks.begin(), record.marks.end());
    }
    if (catalog.marks.empty()) {
        return fail("no zipline marks recorded for " + map_id);
    }

    // 2. 标定。没有这一帧就换不了坐标, 直接失败而不是猜。
    const std::filesystem::path frames_path = zipline::ZiplineFrames::DefaultPath();
    if (!catalog.frames.load(frames_path)) {
        return fail("zipline frames are corrupted: " + frames_path.string());
    }
    // map_id (map02) 与标定的 zone_name (map02base) 不是同一个串, 用上游的别名表换算
    const std::string nav_zone = InferBaseNavZone({}, map_id);
    if (nav_zone.empty()) {
        return fail("no base nav zone for map " + map_id);
    }
    catalog.frame = catalog.frames.findByZone(nav_zone);
    if (catalog.frame == nullptr) {
        return fail("no calibration frame for zone " + nav_zone);
    }

    LogInfo << "ZiplineChain: catalog loaded" << VAR(map_id) << VAR(catalog.marks.size()) << VAR(catalog.frame->zone_name);
    return catalog;
}

bool LoadChains(
    const ChainCatalog& catalog,
    std::vector<ChainDef>* chains,
    std::vector<ChainReject>* rejected,
    std::string* error)
{
    const auto fail = [error](const std::string& why) {
        if (error != nullptr) {
            *error = why;
        }
        return false;
    };

    chains->clear();
    rejected->clear();

    const std::filesystem::path path = chains_path();
    std::ifstream stream(path);
    if (!stream) {
        return fail("chain file not found: " + path.string());
    }
    std::string text((std::istreambuf_iterator<char>(stream)), std::istreambuf_iterator<char>());
    const auto parsed = json::parse(text);
    if (!parsed || !parsed->is_object()) {
        return fail("chain file is not a json object: " + path.string());
    }
    const json::object& root = parsed->as_object();
    if (!root.contains("chains") || !root.at("chains").is_array()) {
        return fail("chain file has no chains array");
    }

    for (const json::value& item : root.at("chains").as_array()) {
        if (!item.is_object()) {
            continue;
        }
        const json::object& object = item.as_object();
        ChainDef chain;
        chain.id = object.get("id", std::string {});
        chain.title = object.get("title", std::string {});
        chain.map_id = object.get("map_id", std::string {});
        if (chain.id.empty()) {
            rejected->push_back(ChainReject { .id = {}, .title = chain.title, .reason = "no_id" });
            continue;
        }
        if (chain.map_id != catalog.map_id) {
            continue; // 别的地图的链, 静默跳过
        }
        if (!object.contains("towers") || !object.at("towers").is_array()) {
            rejected->push_back(ChainReject { .id = chain.id, .title = chain.title, .reason = "no_towers" });
            continue;
        }

        const auto& keys = object.at("towers").as_array();
        if (keys.size() < 2) {
            rejected->push_back(ChainReject { .id = chain.id, .title = chain.title, .reason = "too_short" });
            continue;
        }

        bool broken = false;
        for (const json::value& key_value : keys) {
            if (!key_value.is_string()) {
                rejected->push_back(ChainReject { .id = chain.id, .title = chain.title, .reason = "bad_key" });
                broken = true;
                break;
            }
            double x = 0.0;
            double z = 0.0;
            if (!parse_tower_key(key_value.as_string(), &x, &z)) {
                rejected->push_back(ChainReject { .id = chain.id, .title = chain.title, .reason = "bad_key" });
                broken = true;
                break;
            }
            // 门禁: 塔必须在导入的塔数据里精确存在
            const zipline::ZiplineMark* mark = find_mark(catalog.marks, x, z);
            if (mark == nullptr) {
                rejected->push_back(
                    ChainReject { .id = chain.id, .title = chain.title, .reason = "tower_missing", .value = x, .limit = z });
                broken = true;
                break;
            }
            const zipline::ZiplineNode node = catalog.frame->project(*mark);
            chain.towers.push_back(ChainTower {
                .world_x = mark->x,
                .world_y = mark->y,
                .world_z = mark->z,
                .px_x = node.x,
                .px_y = node.y,
                .height = node.height,
                .template_id = mark->template_id,
                .level_id = mark->level_id,
            });
        }
        if (broken) {
            continue;
        }

        // 门禁: 相邻塔必须真的连得上
        bool span_over = false;
        for (size_t i = 0; i + 1 < chain.towers.size(); ++i) {
            const ChainTower& a = chain.towers[i];
            const ChainTower& b = chain.towers[i + 1];
            const double rise = std::max(0.0, std::abs(b.world_y - a.world_y) - kRecordedRiseErrorWu);
            const double span = std::hypot(b.world_x - a.world_x, rise, b.world_z - a.world_z);
            const double limit = std::min(catalog.frames.maxSpan(a.template_id), catalog.frames.maxSpan(b.template_id));
            if (limit <= 0.0 || span > limit) {
                rejected->push_back(ChainReject {
                    .id = chain.id, .title = chain.title, .reason = "span_over", .value = span, .limit = limit });
                span_over = true;
                break;
            }
            if (limit - span < kSpanWarnMarginWu) {
                LogWarn << "ZiplineChain: span is close to the limit" << VAR(chain.id) << VAR(i) << VAR(span) << VAR(limit);
            }
        }
        if (span_over) {
            continue;
        }

        chains->push_back(std::move(chain));
    }

    if (chains->empty()) {
        return fail("no usable chain for map " + catalog.map_id);
    }
    LogInfo << "ZiplineChain: chains loaded" << VAR(chains->size()) << VAR(rejected->size());
    return true;
}

bool ReadGateAnchors(const std::vector<Waypoint>& path, GateAnchors* anchors, std::string* error)
{
    const auto fail = [error](const std::string& why) {
        if (error != nullptr) {
            *error = why;
        }
        return false;
    };

    // 链首: 第一个 NAVMESH, 也就是作者写的「走到塔下」
    bool head_found = false;
    for (const Waypoint& waypoint : path) {
        if (waypoint.action != ActionType::NAVMESH || !waypoint.has_position) {
            continue;
        }
        anchors->head = WorldPointPx { .x = waypoint.x, .y = waypoint.y };
        head_found = true;
        break;
    }
    if (!head_found) {
        return fail("route has no NAVMESH point");
    }

    // 链尾: 最后一个 INTERACT, 也就是交货点
    bool tail_found = false;
    for (auto it = path.rbegin(); it != path.rend(); ++it) {
        if (it->action != ActionType::INTERACT || !it->has_position) {
            continue;
        }
        anchors->tail = WorldPointPx { .x = it->x, .y = it->y };
        tail_found = true;
        break;
    }
    if (!tail_found) {
        return fail("route has no INTERACT point");
    }

    LogInfo << "ZiplineChain: gate anchors" << VAR(anchors->head.x) << VAR(anchors->head.y) << VAR(anchors->tail.x)
            << VAR(anchors->tail.y);
    return true;
}

bool MatchChainStrict(
    const ChainCatalog& catalog,
    const std::vector<ChainDef>& chains,
    const GateAnchors& anchors,
    ChainMatch* match)
{
    if (match == nullptr) {
        return false;
    }

    const ChainDef* best = nullptr;
    double best_total = 0.0;
    for (const ChainDef& chain : chains) {
        if (chain.map_id != catalog.map_id || chain.towers.size() < 2) {
            continue;
        }
        const ChainTower& head = chain.towers.front();
        const ChainTower& tail = chain.towers.back();
        const double head_px = std::hypot(head.px_x - anchors.head.x, head.px_y - anchors.head.y);
        const double tail_px = std::hypot(tail.px_x - anchors.tail.x, tail.px_y - anchors.tail.y);

        // 严格门禁: 两端都必须在阈值内, 任一不过就换下一条
        if (head_px > kGateTolerancePx) {
            LogInfo << "ZiplineChain: rejected, head too far from depot" << VAR(chain.id) << VAR(head_px) << VAR(kGateTolerancePx);
            continue;
        }
        if (tail_px > kGateTolerancePx) {
            LogInfo << "ZiplineChain: rejected, tail too far from destination" << VAR(chain.id) << VAR(tail_px)
                    << VAR(kGateTolerancePx);
            continue;
        }
        if (best == nullptr || head_px + tail_px < best_total) {
            best = &chain;
            best_total = head_px + tail_px;
        }
    }

    if (best == nullptr) {
        LogWarn << "ZiplineChain: no chain passes the strict gate" << VAR(chains.size());
        return false;
    }
    match->chain = best;
    match->head_px = std::hypot(best->towers.front().px_x - anchors.head.x, best->towers.front().px_y - anchors.head.y);
    match->tail_px = std::hypot(best->towers.back().px_x - anchors.tail.x, best->towers.back().px_y - anchors.tail.y);
    LogInfo << "ZiplineChain: matched" << VAR(best->id) << VAR(best->title) << VAR(match->head_px) << VAR(match->tail_px);
    return true;
}

} // namespace mapnavigator::chain
