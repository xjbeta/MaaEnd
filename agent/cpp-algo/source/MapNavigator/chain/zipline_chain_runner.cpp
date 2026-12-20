#include "zipline_chain_runner.h"

#include <cmath>
#include <cstring>
#include <optional>
#include <string>
#include <utility>
#include <vector>

#include <MaaUtils/Logger.h>
#include <meojson/json.hpp>

#include "../../Common/notice.h"
#include "../navi_config.h"
#include "../navi_controller.h"
#include "../navi_domain_types.h"
#include "../navi_log.h"
#include "../navi_math.h"
#include "../navi_param.h"
#include "../navi_param_parser.h"
#include "../navi_position.h"
#include "../process_state.h"
#include "../sensing/pipeline_node_reader.h"
#include "../zipline/zipline_leg_planner.h"
#include "../zipline/zipline_preference.h"
#include "../zipline/zipline_types.h"
#include "zipline_chain_catalog.h"
#include "zipline_chain_health.h"

namespace mapnavigator::chain
{

namespace
{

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
    // 可选: 打开调试截图。路线定义里不带它, 由调用方按需覆盖,
    // 这样验证任务可以直接复用送货任务的路线节点, 不必复制一份 path。
    std::optional<bool> debug_capture;
    // 可选: 到链尾就收工, 不走去交货点那一段。验证任务用:
    // 身上没有送货委托时终点交互根本不会出现, 拿它判失败会冤枉链。
    bool stop_at_tail = false;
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
    out->stop_at_tail = object.get("stop_at_tail", false);
    if (object.contains("debug_capture") && object.at("debug_capture").is_boolean()) {
        out->debug_capture = object.at("debug_capture").as_boolean();
    }
    if (object.contains("path")) {
        // 内联路线: 参数里直接带 path, 不从别处读
        json::object route;
        route["path"] = object.at("path");
        for (const char* key : { "zip", "heading_source", "arrival_timeout", "sprint_threshold", "debug_capture" }) {
            if (object.contains(key)) {
                route[key] = object.at(key);
            }
        }
        out->inline_route = json::value(std::move(route));
    }
    return !out->map_id.empty() && (out->inline_route.has_value() || !out->route_node.empty());
}

// 路线相关的键。route_node 里还带着 ZiplineChainAction 自己的参数（map_id 等），
// 整份丢给 TryParseNaviParam 不干净，两边统一只挑这些键。
constexpr const char* kRouteKeys[] = { "zip", "heading_source", "arrival_timeout", "sprint_threshold", "debug_capture" };

// MaaContextGetNodeData 回吐的是框架归一化后的结构, 不是作者写的原始 JSON:
//
//   { "recognition": { "type": "DirectHit", "param": { ... } },
//     "action":      { "type": "Custom",
//                      "param": { "custom_action": "ZiplineChainAction",
//                                 "custom_action_param": { "path": [...] } } } }
//
// 所以 custom_action_param 在 action.param 底下, 顶层没有。见 MaaFramework 的
// PipelineDumper::dump_act(Action::Type::Custom) —— 它写的是 JCustomAction。
const json::value* find_custom_action_param(const json::object& node)
{
    if (node.contains("action") && node.at("action").is_object()) {
        const json::object& action = node.at("action").as_object();
        if (action.contains("param") && action.at("param").is_object()) {
            const json::object& param = action.at("param").as_object();
            if (param.contains("custom_action_param")) {
                return &param.at("custom_action_param");
            }
        }
    }
    // 兜底: 万一将来框架改成回吐原始节点, 顶层也能认
    if (node.contains("custom_action_param")) {
        return &node.at("custom_action_param");
    }
    return nullptr;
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
    const json::value* raw = find_custom_action_param(*object);
    if (raw == nullptr) {
        // 带上节点里实际的键和动作类型, 下次读错能一眼看出是哪一层变了
        const std::string action_type = [&object] {
            if (!object->contains("action") || !object->at("action").is_object()) {
                return std::string {};
            }
            return object->at("action").as_object().get("type", std::string {});
        }();
        LogWarn << "ZiplineChain: route node has no custom_action_param" << VAR(node) << VAR(action_type)
                << VAR_AS(node_keys, object->size());
        return false;
    }
    if (!raw->is_object() || !raw->as_object().contains("path")) {
        LogWarn << "ZiplineChain: route node param has no path" << VAR(node);
        return false;
    }
    // 只挑路线键: 节点里属于 ZiplineChainAction 自己的 map_id / chain_id 不该进 NaviParam
    json::object route;
    route["path"] = raw->as_object().at("path");
    for (const char* key : kRouteKeys) {
        if (raw->as_object().contains(key)) {
            route[key] = raw->as_object().at(key);
        }
    }
    if (!TryParseNaviParam(out, json::value(std::move(route)), "ZiplineChainAction")) {
        LogWarn << "ZiplineChain: cannot parse route node into NaviParam" << VAR(node);
        return false;
    }
    return true;
}

// 调用方覆盖路线节点上的调试开关。验证任务要截图, 送货任务不要 ——
// 写盘是同步 IO, 滑行途中开会拖慢每一拍。
void apply_debug_override(const std::optional<bool>& debug_capture, NaviParam* route)
{
    if (debug_capture.has_value()) {
        route->debug_capture = *debug_capture;
    }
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

// 路线里第一个带坐标的点。stop_at_tail 用它当收尾终点 —— 作者的接近点比塔坐标可靠。
std::optional<Waypoint> first_positioned_waypoint(const std::vector<Waypoint>& waypoints)
{
    for (const Waypoint& waypoint : waypoints) {
        if (waypoint.has_position) {
            return waypoint;
        }
    }
    return std::nullopt;
}

// 下索后摆朝向用的点。离落点太近时方位就是噪声, 上游同样的处理是跳过这一步。
std::optional<ZiplineMountSpot> pick_exit_aim(const std::vector<Waypoint>& trailing, const ChainTower& tail)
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

// 把一条链铺成上游认得的滑索航点（INTERACT + zipline_hop）。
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

        // 上游现在用带 zipline_hop 的 INTERACT 航点表示上索点；
        // 链首航点落在作者路线走到链首的位置，后续跳落在塔上。
        const bool first_hop = hop == 0;
        Waypoint waypoint {
            .x = first_hop && head_stand ? head_stand->x : from.px_x,
            .y = first_hop && head_stand ? head_stand->y : from.px_y,
            .action = ActionType::INTERACT,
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
        // 本跳落点之后的塔。连跳会越过落点停在其中一根, 落地认出它就能接着滑。
        // 不含链尾: 落在链尾要走 chain_tail 收尾(下索交货), 当成"站在中间塔上"
        // 交给导航会让它发现后面没有下一跳, 直接重规划走路回起点。
        for (size_t ahead = hop + 2; ahead + 1 < chain.towers.size(); ++ahead) {
            plan.chain_remaining.push_back(to_node_ref(chain.towers[ahead]));
        }
        // 链上其余塔都算"可能落到的架子": 落错时能立刻认出落在哪一根,
        // 而不是当成一根没见过的野架子
        for (size_t other = 0; other < chain.towers.size(); ++other) {
            if (other != hop && other != hop + 1) {
                plan.bystanders.push_back(to_node_ref(chain.towers[other]));
            }
        }
        // 上索站位。架子坐标是角格锚点, 走到跟前常碰不到设备, 所以链首给两个候选:
        // 架子本身, 以及作者路线里「走到链首」那一点。面板只给离身位最近的设备,
        // 原地重按还是同一个答案, 所以换站位才有意义。
        //
        // 每一跳都要给, 不能只给链首: 连跳落在中间塔后要从脚下接着滑, 那时
        // 上索站位是空的, AdvanceMountSpot 会一步就判 unboardable 丢掉整条链
        // (实测 C→D 就这么退成走路)。中间塔没有作者路线参考点, 只有架子本身。
        if (hop == 0 && head_stand && std::hypot(head_stand->x - from.px_x, head_stand->y - from.px_y) >= 1.0) {
            plan.mount_spots.push_back(ZiplineMountSpot { .x = head_stand->x, .y = head_stand->y });
        }
        plan.mount_spots.push_back(ZiplineMountSpot { .x = from.px_x, .y = from.px_y });
        // 只有链尾那一跳需要下索后摆朝向
        if (hop + 2 == chain.towers.size() && exit_aim) {
            plan.exit_aim = *exit_aim;
        }
        waypoint.zipline_hop = plan;
        path->push_back(waypoint);
    }
}

// 把链插进目的地路线里, 位置是「走到链首」之后、「去交货点」之前。
// stop_at_tail 为真时只保留到链尾, 交货那一段整段丢掉 —— 验证任务只需要证明链走通。
bool splice_chain_into_route(
    const NaviParam& destination_route,
    const ChainDef& chain,
    bool stop_at_tail,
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

    const std::vector<Waypoint> trailing(source.begin() + static_cast<std::ptrdiff_t>(first_navmesh + 1), source.end());
    if (trailing.empty()) {
        *error = "destination route has nothing after the chain head";
        return false;
    }

    // 链首站位: 作者路线走到链首的那一点
    const std::optional<WorldPointPx> head_stand = WorldPointPx { .x = source[first_navmesh].x, .y = source[first_navmesh].y };
    // 到链尾就收工时不需要摆下索朝向 —— 后面没有要走的路
    const std::optional<ZiplineMountSpot> exit_aim = stop_at_tail ? std::nullopt : pick_exit_aim(trailing, chain.towers.back());

    out->path.clear();
    // 1. 走到链首之前的部分原样保留
    out->path.insert(out->path.end(), source.begin(), source.begin() + static_cast<std::ptrdiff_t>(first_navmesh + 1));
    // 2. 链
    append_chain_hops(&out->path, chain, exit_aim, head_stand);
    if (stop_at_tail) {
        // 3a. 验证任务: 交货那一段整段丢掉, 只补一个链尾落点当终点。
        //     不能直接删干净: 最后一个滑索航点的坐标是「上索的那根塔」,
        //     把它当终点会让终点判据落在倒数第二根塔上, 人已经滑到链尾反而判没到。
        //
        //     优先用作者路线里那个交货接近点 —— 它就在链尾塔旁边 (实测差 3~4 px),
        //     而且 target_deck_y 是作者调过的面高; 塔高来自塔数据, 与 navmesh 面高
        //     不是同一套语义, 拿它钉层可能落在隔壁层。作者点缺失时才退回塔坐标。
        const std::optional<Waypoint> authored_stop = first_positioned_waypoint(trailing);
        Waypoint finish;
        if (authored_stop) {
            finish = *authored_stop;
            finish.action = ActionType::NAVMESH;
            // 交货那一步的交互不属于链的验证范围, 剥掉
            finish.interact_text.clear();
            finish.interact_text_node.clear();
            finish.interact_scan.clear();
            finish.interact_rec = false;
        }
        else {
            const ChainTower& tail = chain.towers.back();
            finish = Waypoint {
                .x = tail.px_x,
                .y = tail.px_y,
                .action = ActionType::NAVMESH,
            };
            finish.target_deck_y = tail.height;
        }
        finish.strict_arrival = true;
        out->path.push_back(finish);
        return true;
    }
    // 3b. 送货任务: 交货点之后的部分原样保留
    out->path.insert(out->path.end(), trailing.begin(), trailing.end());
    return true;
}

// 按 id 或两端锚点选链
const ChainDef* select_chain(
    const ChainActionParam& action_param,
    const ChainCatalog& catalog,
    const std::vector<ChainDef>& chains,
    const NaviParam& route,
    ChainMatch* match,
    std::string* error)
{
    if (!action_param.chain_id.empty()) {
        for (const ChainDef& chain : chains) {
            if (chain.id == action_param.chain_id) {
                return &chain;
            }
        }
        *error = "requested chain not found: " + action_param.chain_id;
        return nullptr;
    }
    GateAnchors anchors;
    if (!ReadGateAnchors(route.path, &anchors, error)) {
        return nullptr;
    }
    if (!MatchChainStrict(catalog, chains, anchors, match)) {
        *error = "no chain passes the gate";
        return nullptr;
    }
    return match->chain;
}

} // namespace

ChainRunResult RunZiplineChainRoute(MaaContext* context, const char* raw_param)
{
    ChainRunResult result;
    ChainActionParam action_param;
    if (!parse_param(raw_param, &action_param)) {
        LogError << "ZiplineChain: bad params" << VAR(raw_param);
        result.reason = "bad params";
        return result;
    }

    // 1. 门禁: 塔数据 + 标定
    std::string error;
    std::optional<ChainCatalog> catalog = LoadCatalog(action_param.map_id, &error);
    if (!catalog) {
        LogWarn << "ZiplineChain: catalog rejected" << VAR(error);
        result.reason = "catalog rejected: " + error;
        return result;
    }

    // 2. 门禁: 链数据本身
    std::vector<ChainDef> chains;
    std::vector<ChainReject> rejected;
    if (!LoadChains(*catalog, &chains, &rejected, &error)) {
        LogWarn << "ZiplineChain: chains rejected" << VAR(error) << VAR(rejected.size());
        result.reason = "chains rejected: " + error;
        return result;
    }

    // 3. 读路线。门禁锚点与最终路线都来自它。
    NaviParam route;
    if (!read_route_param(action_param, context, &route)) {
        result.reason = "cannot read the route";
        return result;
    }
    apply_debug_override(action_param.debug_capture, &route);

    // 4. 选链: 两端锚点都要贴近
    ChainMatch match;
    const ChainDef* chosen = select_chain(action_param, *catalog, chains, route, &match, &error);
    if (chosen == nullptr) {
        LogWarn << "ZiplineChain: no usable chain" << VAR(error);
        result.reason = error;
        return result;
    }

    LogInfo << "ZiplineChain: selected" << VAR(chosen->id) << VAR(chosen->title) << VAR(chosen->towers.size()) << VAR(match.head_px)
            << VAR(match.tail_px);
    result.chain_id = chosen->id;

    // 5. 健康状态: 失败攒够次数的链不再选, 直接让 pipeline 走路
    std::string health_error;
    LoadChainHealth(&health_error);
    const ChainHealth health = GetChainHealth(chosen->id);
    if (!ChainUsable(health)) {
        LogWarn << "ZiplineChain: chain disabled, needs manual fixing" << VAR(chosen->id) << VAR(health.proven)
                << VAR(health.landed_off_target) << VAR(health.failures) << VAR_AS(total, ChainFailureTotal(health))
                << VAR_AS(limit, kChainFailureLimit);
        // 用户可见的警告: 这条链已经停用, 本次改走走路/上游规划, 需要人工修正塔序列
        common::notice::Publish(
            context,
            common::notice::Text("zipline.chain_disabled", { static_cast<int64_t>(ChainFailureTotal(health)) }));
        result.reason = "chain disabled";
        return result;
    }
    LogInfo << "ZiplineChain: health" << VAR(chosen->id) << VAR_AS(proven, health.proven) << VAR(health.landed_off_target)
            << VAR(health.failures) << VAR_AS(uses, health.uses);

    // 6. 把链插进路线
    NaviParam param = route;
    if (!splice_chain_into_route(route, *chosen, action_param.stop_at_tail, &param, &error)) {
        LogWarn << "ZiplineChain: cannot splice the chain into the route" << VAR(error);
        result.reason = error;
        return result;
    }

    // 这一段自己带滑索航点, 不要再让上游规划器插一遍滑索
    param.zipline_enabled = false;
    param.normalize_position_via_navmesh = true;
    // authored_path 由 navigate_with_backend 自己赋值, 这里不要动:
    // 失败重规划要靠它回退到原始路线

    // 与 MapNavigateAction 一样, 开跑前把节点名解析成实际文本
    ResolveInteractTextNodes(&param, context);

    LogInfo << "ZiplineChain: route built" << VAR(param.path.size()) << VAR(chosen->towers.size() - 1);

    ZiplineOutcome* outcome = ThreadZiplineOutcome();
    *outcome = {};
    result.used_chain = true;
    const bool navigated = RunNavigation(&g_chain_process_state, outcome, context, param);
    result.arrived = navigated;
    // 与 MapNavigateAction 一样上报一次: 链降级后改走走路时, 用户要能在界面看到原因
    NoticeZiplineOutcome(&g_chain_process_state.zipline_notices, context, *outcome);

    // 7. 按落点结果更新链的长期健康状态
    const ZiplineChainReport& report = outcome->chain;
    if (report.reached_tail) {
        // 滑到预设链尾即成功, 与导航是否走到交货点无关:
        // 没有可交委托时终点交互不会出现, 那不是链的问题。
        NoteChainArrived(chosen->id);
        // 验证任务到链尾就收工, 后面没有交货点可走, 导航自然报没走完。
        // 这里以链的结果为准, 否则会把一条走通的链判成失败。
        if (action_param.stop_at_tail) {
            result.arrived = true;
        }
    }
    else if (report.off_target) {
        NoteChainLandedOffTarget(chosen->id);
    }
    else if (report.abandoned) {
        NoteChainFailed(chosen->id);
    }
    else if (!navigated) {
        // 既没到链尾也没明确放弃: 多半是走到一半被别的原因打断, 不计入链的账
        LogWarn << "ZiplineChain: navigation stopped without a chain verdict" << VAR(chosen->id) << VAR(report.ran);
    }

    if (!result.arrived) {
        LogWarn << "ZiplineChain: navigation failed" << VAR(chosen->id) << VAR_AS(reached_tail, report.reached_tail);
        return result;
    }
    LogInfo << "ZiplineChain: arrived" << VAR(chosen->id) << VAR_AS(reached_tail, report.reached_tail) << VAR_AS(navigated, navigated);
    return result;
}

} // namespace mapnavigator::chain
