#include "zipline_chain_health.h"

#include <filesystem>
#include <fstream>
#include <iterator>
#include <map>
#include <string>

#include <MaaUtils/Logger.h>
#include <meojson/json.hpp>

#include "../../Common/paths.h"
#include "../../Zipline/ZiplineStore.h"
#include "../navi_log.h"

namespace mapnavigator::chain
{

namespace
{

// 只在本进程内缓存一份。链数量很少(个位数), 不值得做增量写。
std::map<std::string, ChainHealth> g_health;
bool g_loaded = false;

constexpr const char* kStateFileName = "zipline_chains_state.json";

std::filesystem::path state_path()
{
    return common::UserDataPath("debug/record") / kStateFileName;
}

} // namespace

int ChainFailureTotal(const ChainHealth& health)
{
    return health.landed_off_target + health.failures;
}

bool ChainUsable(const ChainHealth& health)
{
    // 落点偏了和整条链失败都是「这条链现在不可靠」的证据, 合并计数。
    // 攒够上限就停用, 等人工修正塔序列后再清零。
    return ChainFailureTotal(health) < kChainFailureLimit;
}

void LoadChainHealth(std::string* error)
{
    g_health.clear();
    g_loaded = true;

    const std::filesystem::path path = state_path();
    std::error_code ec;
    if (!std::filesystem::exists(path, ec)) {
        // 第一次跑, 没有状态文件是正常的
        return;
    }
    std::ifstream ifs(path, std::ios::binary);
    if (!ifs) {
        if (error != nullptr) {
            *error = "cannot open " + path.string();
        }
        return;
    }
    const std::string raw((std::istreambuf_iterator<char>(ifs)), std::istreambuf_iterator<char>());
    if (raw.empty()) {
        return;
    }
    const auto parsed = json::parse(raw);
    if (!parsed || !parsed->is_object()) {
        LogWarn << "ZiplineChainHealth: state file is not a json object, treated as empty" << VAR(path);
        return;
    }
    const json::object& root = parsed->as_object();
    if (!root.contains("chains") || !root.at("chains").is_array()) {
        return;
    }
    for (const json::value& item : root.at("chains").as_array()) {
        if (!item.is_object()) {
            continue;
        }
        const json::object& object = item.as_object();
        const std::string id = object.get("id", std::string {});
        if (id.empty()) {
            continue;
        }
        ChainHealth health;
        health.proven = object.get("proven", false);
        health.landed_off_target = static_cast<int>(object.get("landed_off_target", 0));
        health.failures = static_cast<int>(object.get("failures", 0));
        health.uses = static_cast<int>(object.get("uses", 0));
        g_health[id] = health;
    }
    LogInfo << "ZiplineChainHealth: loaded" << VAR(path) << VAR(g_health.size());
}

ChainHealth GetChainHealth(const std::string& chain_id)
{
    const auto it = g_health.find(chain_id);
    return it == g_health.end() ? ChainHealth {} : it->second;
}

void NoteChainArrived(const std::string& chain_id)
{
    ChainHealth& health = g_health[chain_id];
    const bool first = !health.proven;
    const bool was_failing = ChainFailureTotal(health) > 0;
    health.proven = true;
    // 成功一次就清空累计: 之前的失败更可能是定位抖动、被共享索接走这类偶发问题,
    // 而不是链本身坏了。留着旧账会让一条已经恢复的链被无谓停用。
    health.landed_off_target = 0;
    health.failures = 0;
    ++health.uses;
    if (first) {
        LogInfo << "ZiplineChainHealth: chain proven usable" << VAR(chain_id);
    }
    if (was_failing) {
        LogInfo << "ZiplineChainHealth: failure counters cleared after a successful run" << VAR(chain_id);
    }
    SaveChainHealth();
}

void NoteChainLandedOffTarget(const std::string& chain_id)
{
    ChainHealth& health = g_health[chain_id];
    ++health.landed_off_target;
    ++health.uses;
    LogWarn << "ZiplineChainHealth: landed off target" << VAR(chain_id) << VAR(health.landed_off_target) << VAR(health.failures)
            << VAR_AS(total, ChainFailureTotal(health)) << VAR_AS(limit, kChainFailureLimit) << VAR_AS(unusable, !ChainUsable(health));
    SaveChainHealth();
}

void NoteChainFailed(const std::string& chain_id)
{
    ChainHealth& health = g_health[chain_id];
    ++health.failures;
    ++health.uses;
    LogWarn << "ZiplineChainHealth: chain failed" << VAR(chain_id) << VAR(health.landed_off_target) << VAR(health.failures)
            << VAR_AS(total, ChainFailureTotal(health)) << VAR_AS(limit, kChainFailureLimit) << VAR_AS(unusable, !ChainUsable(health));
    SaveChainHealth();
}

void SaveChainHealth()
{
    json::array chains;
    for (const auto& [id, health] : g_health) {
        chains.push_back(
            json::object {
                { "id", id },
                { "proven", health.proven },
                { "landed_off_target", health.landed_off_target },
                { "failures", health.failures },
                { "uses", health.uses },
            });
    }
    json::object root;
    root["chains"] = std::move(chains);
    const std::filesystem::path path = state_path();
    std::error_code ec;
    std::filesystem::create_directories(path.parent_path(), ec);
    std::ofstream ofs(path, std::ios::binary | std::ios::trunc);
    if (!ofs) {
        LogWarn << "ZiplineChainHealth: cannot write state" << VAR(path);
        return;
    }
    ofs << json::value(std::move(root)).dumps(4);
    ofs.close();
    if (ofs.fail()) {
        LogWarn << "ZiplineChainHealth: write failed" << VAR(path);
    }
}

} // namespace mapnavigator::chain
