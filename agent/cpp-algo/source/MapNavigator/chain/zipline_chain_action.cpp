#include "zipline_chain_action.h"

#include "zipline_chain_runner.h"

namespace mapnavigator::chain
{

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
    return RunZiplineChainRoute(context, custom_action_param).arrived ? 1 : 0;
}

} // namespace mapnavigator::chain
