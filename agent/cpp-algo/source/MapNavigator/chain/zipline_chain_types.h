#pragma once

#include <array>
#include <string>
#include <vector>

namespace mapnavigator::chain
{

// navmesh 像素坐标, 与 Waypoint / INTERACT.target 同一量纲
struct WorldPointPx
{
    double x = 0.0;
    double y = 0.0;
};

// 链里的一根塔。world_* 是森空岛原始坐标, px 是换算后的导航坐标。
// 两者都留着: 世界坐标用来算索长, 像素坐标用来和交货点比对。
struct ChainTower
{
    double world_x = 0.0;
    double world_y = 0.0;
    double world_z = 0.0;
    double px_x = 0.0;
    double px_y = 0.0;
    double height = 0.0;
    std::string template_id;
    std::string level_id;
};

// zipline_chains.json 里的一条链
struct ChainDef
{
    // 稳定标识, 不随 title 变
    std::string id;
    // 只给人看
    std::string title;
    std::string map_id;
    // 有序塔序列, 至少两根
    std::vector<ChainTower> towers;
};

// 被门禁剔除的链, 留给日志和用户提示
struct ChainReject
{
    std::string id;
    std::string title;
    // head_missing / head_far / tail_far / too_short / span_over
    std::string reason;
    // 具体数值, 便于排查
    double value = 0.0;
    double limit = 0.0;
};

// 反查结果
struct ChainMatch
{
    const ChainDef* chain = nullptr;
    // 链首到快递站侧塔下的距离
    double head_px = 0.0;
    // 链尾到交货点的距离
    double tail_px = 0.0;
};

} // namespace mapnavigator::chain
