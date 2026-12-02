#pragma once

#include <MaaFramework/MaaAPI.h>

#include <string>

namespace mapnavigator::chain
{

// 一趟预制链导航的结果。调用方只关心成没成、走没走链, 细节在日志里。
struct ChainRunResult
{
    // 导航整体到达终点(含交货点)。false 时 pipeline 会判这个节点失败。
    bool arrived = false;
    // 本次真的选中并铺了预制链。false 表示门禁没过 / 链被停用, 全程走路。
    bool used_chain = false;
    std::string chain_id;
    // 没走链或失败的原因, 只用于日志
    std::string reason;
};

// 预制滑索链的唯一入口。
//
// 测试任务(ZiplineChainProbe)与送货任务(AutoDelivery 的 WithZipline 路线)都走这里,
// 保证两边是同一套门禁、同一条链数据、同一份健康状态:
//
//   1. 门禁: 塔数据 + 标定 + 链数据, 三份对齐才继续
//   2. 选链: 用交货点与链首锚点严格反查, 两端都得贴近
//   3. 健康: 失败攒够次数的链直接拒绝, 不再浪费时间
//   4. 铺航点: 把链换成上游认得的 ZIPLINE 航点, 执行交给 zipline_ride_machine
//   5. 跑导航, 结束后按落点结果更新链的长期健康状态
//
// raw_param 与 ZiplineChainAction 的 custom_action_param 同格式:
//   { "map_id": "map02", "path": [...], "chain_id": "可选" }
// 或者 { "map_id": "map02", "route_node": "某节点的名字" }。
ChainRunResult RunZiplineChainRoute(MaaContext* context, const char* raw_param);

} // namespace mapnavigator::chain
