#pragma once

#include <MaaFramework/MaaAPI.h>

namespace mapnavigator::chain
{

// 滑索链外挂模块的入口。
//
// 流程:
//   1. 从 custom_action_param 读 map_id / 仓储路线节点 / 目的地路线节点
//   2. 门禁: 塔数据 + 标定 + 链数据, 三份对齐才继续
//   3. 用交货点与快递站锚点严格反查链, 两端都得贴近
//   4. 走到链首塔上索, 然后沿链滑到终点
//
// 任何一步不成立都返回 false, 由 pipeline 决定回退。
MaaBool MAA_CALL ZiplineChainActionRun(
    MaaContext* context,
    MaaTaskId task_id,
    const char* node_name,
    const char* custom_action_name,
    const char* custom_action_param,
    MaaRecoId reco_id,
    const MaaRect* box,
    void* trans_arg);

} // namespace mapnavigator::chain
