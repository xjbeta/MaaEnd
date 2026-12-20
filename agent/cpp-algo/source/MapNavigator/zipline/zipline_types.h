#pragma once

#include <chrono>
#include <cmath>
#include <cstdint>
#include <optional>
#include <string>
#include <vector>

#include "../navi_config.h"
#include "../navi_position.h"

namespace mapnavigator
{

// 身份靠 level_id 加世界坐标, x/y 是定位器像素坐标, 现发现的架子没有世界坐标只能按像素认
struct ZiplineNodeRef
{
    std::string level_id;
    double world_x = 0.0;
    double world_y = 0.0;
    double world_z = 0.0;
    bool has_world = false;
    double x = 0.0;
    double y = 0.0;
    double height = 0.0;
};

inline bool SameTower(const ZiplineNodeRef& a, const ZiplineNodeRef& b)
{
    if (a.has_world && b.has_world) {
        return a.level_id == b.level_id
               && std::hypot(a.world_x - b.world_x, a.world_y - b.world_y, a.world_z - b.world_z) < kZiplineTowerIdentityWu;
    }
    return std::hypot(a.x - b.x, a.y - b.y) < kZiplineLandingBandWu;
}

struct ZiplineHopPlan
{
    ZiplineNodeRef mount;
    ZiplineNodeRef landing;
    // 同一上索架上其它索通向的架子, 挂错索时靠它们认出落在哪
    std::vector<ZiplineNodeRef> siblings;
    // siblings 以外滑这一跳可能落到的架子
    std::vector<ZiplineNodeRef> bystanders;
    // 正数往上滑, 按两端世界坐标算好
    double planned_elevation_deg = 0.0;
    // 第一个就是航点本身的落脚点, 只有链首那一跳有
    std::vector<ZiplineMountSpot> mount_spots;
    bool chain_continues = false;
    // 这一跳所属链上「落点之后的塔」, 从近到远, **不含链尾**。连跳可能越过本跳落点
    // 直接停在其中一根, 认出它就知道连跳成功、人站在哪, 可以从那里接着滑。
    // 链尾不放进这里: 落在链尾说明滑索到头了, 该走下索交货, 而不是当成中间塔交给导航。
    std::vector<ZiplineNodeRef> chain_remaining;
    // 这一跳所属链的最后一根塔。滑行途中点了「直接前往下一连接点」时人会越过中间塔
    // 直接连到更后面, 认出落在链尾就说明滑索到头了, 直接下索交货, 不再重试。
    // 只有本 fork 的链模块会填它; 上游自己规划的多段滑索留空, 保持原有行为。
    std::optional<ZiplineNodeRef> chain_tail;
    // 只有链尾那一跳有值
    std::optional<ZiplineMountSpot> exit_aim;
};

enum class LandingClass
{
    Pending,
    AtTarget, // 首发和重试时是规划落点, 回程时是上索架
    AtOrigin,
    AtOther,
    AtStrayTower, // 滑行过但不在任何已知节点圈内, 脚下是未登记的架子
    Unknown,      // 没滑行过且不在已知圈内, 定位还没对上
};

struct ZiplineLaunch
{
    std::chrono::steady_clock::time_point fired_at {};
    double heading_deg = 0.0;
    int pitch_tier = 0;
    double aim_bias_deg = 0.0;
    LandingClass result = LandingClass::Pending;
    std::optional<ZiplineNodeRef> reached;
    std::optional<NaviPosition> stopped_at;
};

enum class HopOutcome
{
    Completed,
    WrongRope,   // 滑错过, 滑回后重试仍没到
    NoLaunch,    // 逐档俯仰都发射过仍未起滑, 索被挡或未通电
    NotMounted,  // 按键后没上架, 索和架子都不判死
    Unboardable, // 每个站位都没出提示, 不再当上索点
    Lost,        // 落地定位一直对不上
    Dismounted,  // 主动下索交给恢复
    AimFailed,   // 在架上瞄不准放弃
    Rerouted,    // 落到认得的别的架子且还能重试, 就地重规划
};

struct ZiplineHopRecord
{
    ZiplineHopPlan plan;
    std::vector<ZiplineLaunch> launches;
    HopOutcome outcome = HopOutcome::NoLaunch;
    // 从上索架指向到过的错误落点的方位
    std::vector<double> wrong_rope_bearings_deg;
    std::chrono::steady_clock::time_point began_at {};
    std::chrono::steady_clock::time_point ended_at {};
};

using HopLedger = std::vector<ZiplineHopRecord>;

inline bool IsZiplineRopeFailure(HopOutcome outcome)
{
    return outcome == HopOutcome::NoLaunch || outcome == HopOutcome::Lost || outcome == HopOutcome::WrongRope;
}

inline int32_t CountZiplineRopeFailures(const HopLedger& ledger)
{
    int32_t count = 0;
    for (const ZiplineHopRecord& record : ledger) {
        if (IsZiplineRopeFailure(record.outcome)) {
            ++count;
        }
    }
    return count;
}

enum class ZiplineStage
{
    Idle,
    Mounting,
    OnTower,
    Aiming,
    Fired,
    Riding,
    Landed,
    Classified,
    ExitAiming,
    ReturnAiming,
    Dismounting,
    Handoff,
    Failed,
};

enum class MountVerdict
{
    OnTower,
    OnGround,
    Unclear,
};

// fix 只在定位到、不是 held 且朝向有效时有值
struct ZiplineObservation
{
    std::optional<NaviPosition> fix;
    std::chrono::steady_clock::time_point at {};
};

struct HopCompleted
{
    NaviPosition at;
    bool still_on_tower = false;
    // 连跳直接到了链尾: 剩下的滑索航点都不必再走, 由 finish_hop 一次消费掉
    bool reached_chain_tail = false;
};

// 一趟导航里预设链的最终结果。只有 ZiplineChainAction 读它, 用来记链的长期健康状态;
// 上游自动规划的滑索不填, 保持原样。
struct ZiplineChainReport
{
    // 这条路线确实走了预设链(至少发出过一跳)
    bool ran = false;
    // 落点就是预设链尾, 按用户判据这算成功
    bool reached_tail = false;
    // 滑出去了, 但落在链上别的塔, 不是预设链尾(分叉 / 塔数据过时 / 被共享索接走)
    bool off_target = false;
    // 整条链放弃, 已降级到上游瞄准发射
    bool abandoned = false;
};

struct ChainAbandoned
{
    const char* reason = "";
};

struct ReplanRequested
{
    bool still_on_tower = false;
    std::optional<ZiplineNodeRef> on_tower;
};

// 人已经下来了, 换下一个站位再上
struct NeedsReposition
{
};

// 数值按整数写进日志, 不能改
enum class StageResultKind
{
    Continue = 0,
    HopCompleted = 1,
    ChainAbandoned = 2,
    ReplanRequested = 3,
    NeedsReposition = 4,
};

// 只有 kind 对应的那个字段有意义
struct StageResult
{
    StageResultKind kind = StageResultKind::Continue;
    HopCompleted hop_completed;
    ChainAbandoned chain_abandoned;
    ReplanRequested replan_requested;
};

} // namespace mapnavigator
