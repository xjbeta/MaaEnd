#include "zipline_chain_action.h"

#include <cmath>
#include <cstring>
#include <optional>
#include <string>
#include <vector>

#include <MaaUtils/Logger.h>
#include <meojson/json.hpp>

#include "../navi_config.h"
#include "../navi_controller.h"
#include "../navi_domain_types.h"
#include "../navi_math.h"
#include "../navi_param.h"
#include "../navi_param_parser.h"
#include "../navi_position.h"
#include "../process_state.h"
#include "../sensing/pipeline_node_reader.h"
#include "../zipline/zipline_leg_planner.h"
#include "../zipline/zipline_types.h"
#include "zipline_chain_catalog.h"

namespace mapnavigator::chain
{

namespace
{

constexpr MaaBool kMaaTrue = 1;
constexpr MaaBool kMaaFalse = 0;

// 与 MapNavigateAction 共用同一份进程状态, 不另起一份
NavProcessState g_chain_process_state;

struct ChainActionParam
{
    std::string map_id;
    // 可选: 内联路线。为空时从 route_node 读。
    std::optional<json::value> inline_route;
    std::string route_node;
    // 可选: 直接指定链 id, 跳过反查
    std::string chain_id;
};

bool parse_param(const char* raw, ChainActionParam* out)
{
    if (raw == nullptr || std::strlen(raw) == 0) {
        return false;
    }
    const auto parsed = json::parse(raw);
    if (!parsed || !parsed->is_object()) {
        return false;
    }
    const json::object& object = parsed->as_object();
    out->map_id = object.get("map_id", std::string {});
    out->route_node = object.get("route_node", std::string {});
    out->chain_id = object.get("chain_id", std::string {});
    if (object.contains("path")) {
        // 内联路线: 参数里直接带 path, 不从别处读
        json::object route;
        route["path"] = object.at("path");
        for (const char* key : { "zip", "heading_source", "arrival_timeout", "sprint_threshold" }) {
            if (object.contains(key)) {
                route[key] = object.at(key);
            }
        }
        out->inline_route = json::value(std::move(route));
    }
    return !out->map_id.empty() && (out->inline_route.has_value() || !out->route_node.empty());
}

// 解析路线: 优先用参数里内联的 path, 否则读 route_node 节点的 custom_action_param。
bool read_route_param(const ChainActionParam& action_param, MaaContext* context, NaviParam* out)
{
    if (action_param.inline_route) {
        if (!TryParseNaviParam(out, *action_param.inline_route, "ZiplineChainAction")) {
            LogWarn << "ZiplineChain: cannot parse the inline route";
            return false;
        }
        return true;
    }

    const std::string& node = action_param.route_node;
    const auto object = ReadNodeObject(context, node, "ZiplineChainRoute");
    if (!object) {
        LogWarn << "ZiplineChain: cannot read route node" << VAR(node);
        return false;
    }
    // 与 MapNavigateAction 一样: 解析的是 custom_action_param, 不是整个节点
    if (!object->contains("custom_action_param")) {
        LogWarn << "ZiplineChain: route node has no custom_action_param" << VAR(node);
        return false;
    }
    if (!TryParseNaviParam(out, object->at("custom_action_param"), "ZiplineChainAction")) {
        LogWarn << "ZiplineChain: cannot parse route node into NaviParam" << VAR(node);
        return false;
    }
    return true;
}

ZiplineNodeRef to_node_ref(const ChainTower& tower)
{
    ZiplineNodeRef ref;
    ref.level_id = tower.level_id;
    ref.world_x = tower.world_x;
    ref.world_y = tower.world_y;
    ref.world_z = tower.world_z;
    ref.has_world = true;
    ref.x = tower.px_x;
    ref.y = tower.px_y;
    ref.height = tower.height;
    return ref;
}

// 下索后摆朝向用的点。离落点太近时方位就是噪声, 上游同样的处理是跳过这一步。
std::optional<ZiplineMountSpot>
    pick_exit_aim(const std::vector<Waypoint>& trailing, const ChainTower& tail)
{
    std::optional<ZiplineMountSpot> farthest;
    double farthest_distance = 0.0;
    for (const Waypoint& waypoint : trailing) {
        if (!waypoint.has_position) {
            continue;
        }
        const double distance = std::hypot(waypoint.x - tail.px_x, waypoint.y - tail.px_y);
        if (distance >= kNavRunAimReachMinM) {
            return ZiplineMountSpot { .x = waypoint.x, .y = waypoint.y };
        }
        if (distance > farthest_distance) {
            farthest_distance = distance;
            farthest = ZiplineMountSpot { .x = waypoint.x, .y = waypoint.y };
        }
    }
    // 全都在瞄准下限以内: 不摆朝向, 直接下索
    return std::nullopt;
}

// 把一条链铺成上游认得的 ZIPLINE 航点。
//
// 上游 zipline_ride_machine 自己会连跳: 一跳落地后 chain_continues 为真,
// finish_hop 会跳过走位直接发下一跳, 所以这里不需要任何自定义执行器。
// 「对准下一根塔 + 压俯仰 + 出发 + 滑行中每秒点一次 + 定位判到站 + 落错架子重试」
// 全在上游, 我们只负责把塔序列铺成航点。
void append_chain_hops(
    std::vector<Waypoint>* path,
    const ChainDef& chain,
    const std::optional<ZiplineMountSpot>& exit_aim,
    const std::optional<WorldPointPx>& head_stand)
{
    for (size_t hop = 0; hop + 1 < chain.towers.size(); ++hop) {
        const ChainTower& from = chain.towers[hop];
        const ChainTower& to = chain.towers[hop + 1];

        Waypoint waypoint {
            .x = from.px_x,
            .y = from.px_y,
            .action = ActionType::ZIPLINE,
        };
        waypoint.strict_arrival = true;
        waypoint.target_deck_y = from.height;

        ZiplineHopPlan plan;
        plan.mount = to_node_ref(from);
        plan.landing = to_node_ref(to);
        plan.planned_elevation_deg = CalcElevation(plan.mount, plan.landing);
        plan.chain_continues = hop + 2 < chain.towers.size();
        // 记住链尾塔: 滑行途中连跳可能越过中间塔直接到链尾, 落地时靠它判断「滑索到头了」
        plan.chain_tail = to_node_ref(chain.towers.back());
        // 连点「直接前往下一连接点」的截止时刻。按钮在接近下一根塔约 30m 处才出现,
        // 最后一跳不该再点: 链尾可能挂着共享索, 点了会被接走。所以预算只算到
        // 「到达倒数第二根塔」为止 —— 连跳最远只能停在那里, 之后由最后一跳自己收尾。
        if (hop + 2 < chain.towers.size()) {
            const size_t penultimate = chain.towers.size() - 2;
            double span_px = 0.0;
            for (size_t i = hop + 1; i < penultimate; ++i) {
                span_px += std::hypot(chain.towers[i + 1].px_x - chain.towers[i].px_x, chain.towers[i + 1].px_y - chain.towers[i].px_y);
            }
            plan.tap_deadline_ms =
                static_cast<int32_t>(span_px / kZiplineRideSpeedPxPerSec * 1000.0) + kZiplineNextHopTailGuardMs;
        }
        // 链上其余塔都算"可能落到的架子": 落错时能立刻认出落在哪一根,
        // 而不是当成一根没见过的野架子
        for (size_t other = 0; other < chain.towers.size(); ++other) {
            if (other != hop && other != hop + 1) {
                plan.bystanders.push_back(to_node_ref(chain.towers[other]));
            }
        }
        if (hop == 0) {
            // 上索站位。架子坐标是角格锚点, 走到跟前常碰不到设备, 所以给两个候选:
            // 架子本身, 以及作者路线里「走到链首」那一点。面板只给离身位最近的设备,
            // 原地重按还是同一个答案, 所以换站位才有意义。
            plan.mount_spots.push_back(ZiplineMountSpot { .x = from.px_x, .y = from.px_y });
            if (head_stand && std::hypot(head_stand->x - from.px_x, head_stand->y - from.px_y) >= 1.0) {
                plan.mount_spots.push_back(ZiplineMountSpot { .x = head_stand->x, .y = head_stand->y });
            }
        }
        // 只有链尾那一跳需要下索后摆朝向
        if (hop + 2 == chain.towers.size() && exit_aim) {
            plan.exit_aim = *exit_aim;
        }
        waypoint.zipline_hop = plan;
        path->push_back(waypoint);
    }
}

// 把链插进目的地路线里, 位置是「走到链首」之后、「去交货点」之前。
bool splice_chain_into_route(
    const NaviParam& destination_route,
    const ChainDef& chain,
    NaviParam* out,
    std::string* error)
{
    const std::vector<Waypoint>& source = destination_route.path;

    // 第一个 NAVMESH 是去链首的那一段; 它之后的 NAVMESH 与 INTERACT 是交货
    size_t first_navmesh = source.size();
    for (size_t index = 0; index < source.size(); ++index) {
        if (source[index].action == ActionType::NAVMESH && source[index].has_position) {
            first_navmesh = index;
            break;
        }
    }
    if (first_navmesh == source.size()) {
        *error = "destination route has no NAVMESH waypoint";
        return false;
    }

    const std::vector<Waypoint> trailing(
        source.begin() + static_cast<std::ptrdiff_t>(first_navmesh + 1),
        source.end());
    if (trailing.empty()) {
        *error = "destination route has nothing after the chain head";
        return false;
    }

    // 链首站位: 作者路线走到链首的那一点
    const std::optional<WorldPointPx> head_stand =
        WorldPointPx { .x = source[first_navmesh].x, .y = source[first_navmesh].y };
    const std::optional<ZiplineMountSpot> exit_aim = pick_exit_aim(trailing, chain.towers.back());

    out->path.clear();
    // 1. 走到链首之前的部分原样保留
    out->path.insert(out->path.end(), source.begin(), source.begin() + static_cast<std::ptrdiff_t>(first_navmesh + 1));
    // 2. 链
    append_chain_hops(&out->path, chain, exit_aim, head_stand);
    // 3. 交货点之后的部分原样保留
    out->path.insert(out->path.end(), trailing.begin(), trailing.end());
    return true;
}

} // namespace

MaaBool MAA_CALL ZiplineChainActionRun(
    MaaContext* context,
    [[maybe_unused]] MaaTaskId task_id,
    [[maybe_unused]] const char* node_name,
    [[maybe_unused]] const char* custom_action_name,
    const char* custom_action_param,
    [[maybe_unused]] MaaRecoId reco_id,
    [[maybe_unused]] const MaaRect* box,
    [[maybe_unused]] void* trans_arg)
{
    ChainActionParam action_param;
    if (!parse_param(custom_action_param, &action_param)) {
        LogError << "ZiplineChain: bad params" << VAR(custom_action_param);
        return kMaaFalse;
    }

    // 1. 门禁: 塔数据 + 标定
    std::string error;
    std::optional<ChainCatalog> catalog = LoadCatalog(action_param.map_id, &error);
    if (!catalog) {
        LogWarn << "ZiplineChain: catalog rejected" << VAR(error);
        return kMaaFalse;
    }

    // 2. 门禁: 链数据本身
    std::vector<ChainDef> chains;
    std::vector<ChainReject> rejected;
    if (!LoadChains(*catalog, &chains, &rejected, &error)) {
        LogWarn << "ZiplineChain: chains rejected" << VAR(error) << VAR(rejected.size());
        return kMaaFalse;
    }

    // 3. 读路线。门禁锚点与最终路线都来自它。
    NaviParam route;
    if (!read_route_param(action_param, context, &route)) {
        return kMaaFalse;
    }

    // 4. 门禁: 两端锚点都要贴近
    const ChainDef* chosen = nullptr;
    ChainMatch match;
    if (!action_param.chain_id.empty()) {
        for (const ChainDef& chain : chains) {
            if (chain.id == action_param.chain_id) {
                chosen = &chain;
                break;
            }
        }
        if (chosen == nullptr) {
            LogWarn << "ZiplineChain: requested chain not found" << VAR(action_param.chain_id);
            return kMaaFalse;
        }
    }
    else {
        GateAnchors anchors;
        if (!ReadGateAnchors(route.path, &anchors, &error)) {
            LogWarn << "ZiplineChain: cannot read gate anchors" << VAR(error);
            return kMaaFalse;
        }
        if (!MatchChainStrict(*catalog, chains, anchors, &match)) {
            LogWarn << "ZiplineChain: no chain passes the gate";
            return kMaaFalse;
        }
        chosen = match.chain;
    }

    LogInfo << "ZiplineChain: selected" << VAR(chosen->id) << VAR(chosen->title) << VAR(chosen->towers.size()) << VAR(match.head_px)
            << VAR(match.tail_px);

    // 5. 把链插进路线
    NaviParam param = route;
    if (!splice_chain_into_route(route, *chosen, &param, &error)) {
        LogWarn << "ZiplineChain: cannot splice the chain into the route" << VAR(error);
        return kMaaFalse;
    }

    // 这一段自己带 ZIPLINE 航点, 不要再让上游规划器插一遍滑索
    param.zipline_enabled = false;
    param.normalize_position_via_navmesh = true;
    // authored_path 由 navigate_with_backend 自己赋值, 这里不要动:
    // 失败重规划要靠它回退到原始路线

    // 与 MapNavigateAction 一样, 开跑前把节点名解析成实际文本
    ResolveInteractTextNodes(&param, context);

    LogInfo << "ZiplineChain: route built" << VAR(param.path.size()) << VAR(chosen->towers.size() - 1);

    ZiplineOutcome* outcome = ThreadZiplineOutcome();
    *outcome = {};
    const bool arrived = RunNavigation(&g_chain_process_state, outcome, context, param);
    if (!arrived) {
        LogWarn << "ZiplineChain: navigation failed" << VAR(chosen->id);
        return kMaaFalse;
    }
    LogInfo << "ZiplineChain: arrived" << VAR(chosen->id);
    return kMaaTrue;
}

} // namespace mapnavigator::chain
