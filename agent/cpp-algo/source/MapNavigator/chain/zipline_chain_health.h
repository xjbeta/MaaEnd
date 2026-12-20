#pragma once

#include <string>

namespace mapnavigator::chain
{

// 一条预制链的长期健康状态。按链的稳定 id 记, 与链数据文件分开存 ——
// zipline_chains.json 是手工维护的塔序列, 不该被运行时反复改写。
//
// 判据(用户定):
//   - 成功滑到过预设链尾一次 → proven, 长期有效; 累计次数清零
//   - 两类失败合计满 3 次 → 永久禁用, 界面给警告, 等人工修正
//       landed_off_target: 滑出去了但落点不是预设链尾
//       failures:          整条链失败(上不去 / 发射失败 / 中途降级)
struct ChainHealth
{
    // 至少成功滑到过一次预设链尾。为真时这条链长期有效。
    bool proven = false;
    // 滑出去了但落点和预设链尾对不上, 累计次数
    int landed_off_target = 0;
    // 整条链失败, 累计次数
    int failures = 0;
    // 这条链被真正用来跑过多少趟。同图只有 3~4 个收货点、我们只用其中两个,
    // 靠它看出哪几条是主力, 哪几条只是备选。
    int uses = 0;
};

// 两类失败合计。达到上限即永久禁用。
int ChainFailureTotal(const ChainHealth& health);

// 这条链还能不能选。proven 本身不参与判定 —— 没证明过也能试,
// 只有失败攒够了才禁。
bool ChainUsable(const ChainHealth& health);

// 两类失败合计到这么多次就不再选这条链
constexpr int kChainFailureLimit = 3;

// 读 / 写 debug/record/zipline_chains_state.json。文件不存在时返回空表, 不报错。
// 写失败只打日志, 不影响本次导航。
void LoadChainHealth(std::string* error);
ChainHealth GetChainHealth(const std::string& chain_id);
// 成功滑到预设链尾: 记为长期有效, 并清空全部累计次数
void NoteChainArrived(const std::string& chain_id);
// 滑出去了但落点不是预设链尾: 计数加一
void NoteChainLandedOffTarget(const std::string& chain_id);
// 整条链失败: 计数加一
void NoteChainFailed(const std::string& chain_id);
// 把内存里的状态写回磁盘
void SaveChainHealth();

} // namespace mapnavigator::chain
