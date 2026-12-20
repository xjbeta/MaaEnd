#pragma once

#include <MaaFramework/MaaAPI.h>

namespace mapnavigator::chain
{

// MaaFramework 的注册入口。真正的逻辑在 zipline_chain_runner.h 的
// RunZiplineChainRoute —— 测试任务与送货任务都调那一份, 这里只是薄壳。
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
