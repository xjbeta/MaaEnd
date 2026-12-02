// OutpostTrading Task 模板数据

import {existsSync} from "node:fs";

import {readJsonc} from "../jsonc.mjs";
import {outpostTradingLocations, toPascalCase} from "./model.mjs";
import {
    outpostTradingActivityItemIDs,
    outpostTradingSelectableItems,
    outpostTradingSelectionData,
} from "./selection-data.mjs";

const zhCNLocale = readJsonc(new URL("../../../assets/locales/interface/zh_cn.json", import.meta.url));
const UI_ITEM_DIR = new URL("../../../assets/resource/image/UI/Item/", import.meta.url);

function buildItemIcon(itemId) {
    if (!itemId || !existsSync(new URL(`${itemId}.png`, UI_ITEM_DIR))) {
        return undefined;
    }
    return `resource/image/UI/Item/${itemId}.png`;
}

// 建立中文物品名到 interface locale key 的反查表。
function buildItemLocaleKeyByCNName() {
    const map = new Map();
    for (const [
        localeKey,
        localeValue,
    ] of Object.entries(zhCNLocale)) {
        if (!localeKey.startsWith("item.")) continue;
        const itemKey = localeKey.slice("item.".length);
        map.set(localeValue, itemKey);
    }
    return map;
}

// 中文物品名 → locales/interface/zh_cn.json 中 `item.*` 的后缀 key。
// 用于反查物品的 i18n key，进而生成 `$item.xxx` 形式的可翻译 label。
const ITEM_LOCALE_KEY_BY_CN_NAME = buildItemLocaleKeyByCNName();
// 构造自动干员 CustomRecognition 的完整参数，供默认节点和强制刷新覆盖复用。
function buildOperatorRecognitionParam(usage, location, mode = "cache", result = undefined) {
    return {
        mode,
        usage,
        location,
        ...(result ? {result} : {}),
        roi: [
            164,
            121,
            700,
            430,
        ],
    };
}

// 复用运行时选品数据生成器提供的可选物品，确保 Task 与 Go 使用同一过滤结果。
const ITEMS = {};
for (const item of outpostTradingSelectableItems) {
    const localeKey = ITEM_LOCALE_KEY_BY_CN_NAME.get(item.name);
    const key = localeKey ?? toPascalCase(item.id.replace(/^item_/, ""));
    ITEMS[key] = {
        id: item.id,
        name: item.name,
        label: localeKey ? `$item.${localeKey}` : null,
    };
}

// RegionPrefix → 该区域下所有 `${RegionPrefix}${LocationId}` 的列表，
// 模板里 SellOptions 字段直接消费，让任意一个售卖点能枚举出同区域的全部目标。
const SETTLEMENT_REGION_MAP = outpostTradingLocations.reduce((acc, location) => {
    acc[location.RegionPrefix] = acc[location.RegionPrefix] || [];
    acc[location.RegionPrefix].push(`${location.RegionPrefix}${location.LocationId}`);
    return acc;
}, {});

// 每个地区的优先售卖选项只列出该地区至少一个据点可售的物品，并记录最高单价。
// 下拉选项与游戏货架一致按单价降序排列，同价保持 ITEMS 的稳定来源顺序。
const ITEM_PRICE_BY_ID = new Map();
const PRIORITY_ITEM_PRICE_BY_REGION = outpostTradingLocations.reduce((acc, location) => {
    acc[location.RegionPrefix] = acc[location.RegionPrefix] || new Map();
    for (const item of outpostTradingSelectionData.locations[location.LocationId]?.items || []) {
        const globalPrevious = ITEM_PRICE_BY_ID.get(item.item_id);
        if (globalPrevious === undefined || item.unit_price > globalPrevious) {
            ITEM_PRICE_BY_ID.set(item.item_id, item.unit_price);
        }
        const previous = acc[location.RegionPrefix].get(item.item_id);
        if (previous === undefined || item.unit_price > previous) {
            acc[location.RegionPrefix].set(item.item_id, item.unit_price);
        }
    }
    return acc;
}, {});

function compareItemsByUnitPrice(priceByItemID) {
    return (left, right) => priceByItemID.get(right.id) - priceByItemID.get(left.id);
}

const LOCATIONS = outpostTradingLocations;
const REGION_PREFIXES = Object.keys(SETTLEMENT_REGION_MAP);
// 最低售卖单价对所有选品策略生效，默认值过滤掉单价 1 这类不值钱的货品。
const MINIMUM_UNIT_PRICE_DEFAULT = 10;
const TASK_OPTIONS = [
    "SellProductSchedule",
    "SellProductOperatorAutoSwitch",
    "SellProductSelectionStrategy",
    "SellProductStockMinimumUnitPrice",
    "SellProductPriorityRules",
    "SellProductEvenSellRules",
    "SellProductItemReserveRules",
    ...REGION_PREFIXES.map((regionPrefix) => `${regionPrefix}Sell`),
];

// 独立保留规则使用所有据点货品的并集，不提供 Auto，并按游戏货架单价顺序展示。
// 活动物品按活动额度整批卖出，保留规则对其无效，因此不出现在保留选项中。
// 具体货品 case 只通过 attach 注入 itemId；子 input 独占 custom_action_param，
// 避免 MaaFramework 依次应用选项覆盖时完整替换同名字段。
function buildReserveItemCases(slot) {
    return [
        {
            name: "None",
            label: "$task.OutpostTrading.ReserveNone",
        },
        ...Object.values(ITEMS)
            .filter((item) => !outpostTradingActivityItemIDs.has(item.id))
            .sort(compareItemsByUnitPrice(ITEM_PRICE_BY_ID))
            .map((item) => {
                const icon = buildItemIcon(item.id);
                return {
                    name: item.name,
                    ...(item.label ? {label: item.label} : {}),
                    ...(icon ? {icon} : {}),
                    option: [`SellProductReserveItem${slot}Mode`],
                    pipeline_override: {
                        [`OutpostTradingRegisterReserveRule${slot}`]: {
                            attach: {
                                item_id: item.id,
                            },
                        },
                    },
                };
            }),
    ];
}

// 用户通过显式模式选择保留数量或永不售卖；-1 仅作为内部配置哨兵，
// 不要求用户理解或手动输入特殊数值。
function buildReserveModeCases(slot) {
    return [
        {
            name: "Quantity",
            label: "$task.OutpostTrading.ReserveModeQuantity",
            option: [`SellProductReserveItem${slot}Value`],
        },
        {
            name: "NeverSell",
            label: "$task.OutpostTrading.ReserveModeNeverSell",
            pipeline_override: {
                [`OutpostTradingRegisterReserveRule${slot}`]: {
                    custom_action_param: {
                        operation: "register",
                        quantity: -1,
                    },
                },
            },
        },
    ];
}

// 用户指定的六个槽位只调整对应地区的动态优先级。
function buildPriorityItemCases(regionPrefix, slot) {
    const priceByItemID = PRIORITY_ITEM_PRICE_BY_REGION[regionPrefix] || new Map();
    return [
        {
            name: "None",
            label: "$task.OutpostTrading.PriorityNone",
        },
        ...Object.values(ITEMS)
            .filter((item) => priceByItemID.has(item.id))
            .sort(compareItemsByUnitPrice(priceByItemID))
            .map((item) => {
                const icon = buildItemIcon(item.id);
                return {
                    name: item.name,
                    ...(item.label ? {label: item.label} : {}),
                    ...(icon ? {icon} : {}),
                    pipeline_override: {
                        [`OutpostTrading${regionPrefix}RegisterPriorityItem${slot}`]: {
                            custom_action_param: {
                                operation: "register",
                                item_id: item.id,
                            },
                        },
                    },
                };
            }),
    ];
}

// 售卖白名单：参考优先售卖的可选物品列表，但用一个多选（checkbox）选项承载。
// 每个物品 case 覆盖一个固定编号的注册节点，选中即登记；未选中的节点保持空 item_id 直接跳过。
const EVEN_SELL_MAX_ITEMS = 14;
// 白名单可选列表不列低价值物品：这些货卖不了几个券，勾进去只会占槽位。
// 门槛取最低售卖单价的默认值，避免出现「能勾选但运行时又被单价门槛滤掉」的矛盾。
const EVEN_SELL_MIN_UNIT_PRICE = 10;

function buildEvenSellItemCases(regionPrefix) {
    const priceByItemID = PRIORITY_ITEM_PRICE_BY_REGION[regionPrefix] || new Map();
    return Object.values(ITEMS)
        .filter((item) => priceByItemID.has(item.id))
        .filter((item) => priceByItemID.get(item.id) >= EVEN_SELL_MIN_UNIT_PRICE)
        .sort(compareItemsByUnitPrice(priceByItemID))
        .slice(0, EVEN_SELL_MAX_ITEMS)
        .map((item, index) => {
            const icon = buildItemIcon(item.id);
            return {
                name: item.name,
                ...(item.label ? {label: item.label} : {}),
                ...(icon ? {icon} : {}),
                pipeline_override: {
                    [`OutpostTrading${regionPrefix}RegisterEvenSellItem${index + 1}`]: {
                        custom_action_param: {
                            operation: "register_even_sell",
                            item_id: item.id,
                        },
                    },
                },
            };
        });
}

function buildEvenSellRuleSwitchCases(regionPrefixes) {
    return [
        {
            name: "Yes",
            option: regionPrefixes.map((regionPrefix) => `SellProduct${regionPrefix}EvenSellRules`),
            // 售卖白名单与优先售卖互斥：开启后关闭优先售卖总开关，
            // 各地区的优先槽位即便还留着配置也不会参与选品。
            pipeline_override: {
                OutpostTradingConfigurePrioritySession: {
                    custom_action_param: {
                        operation: "configure",
                        enabled: false,
                    },
                },
            },
        },
        {name: "No"},
    ];
}

function buildRegionEvenSellRuleSwitchCases(regionPrefix) {
    return [
        {
            name: "Yes",
            option: [`SellProduct${regionPrefix}EvenSellItems`],
            pipeline_override: {
                [`OutpostTrading${regionPrefix}InitializeEvenSellSession`]: {
                    custom_action_param: {
                        operation: "reset_even_sell",
                        enabled: true,
                    },
                },
            },
        },
        {name: "No"},
    ];
}

function buildPriorityRuleSwitchCases(regionPrefixes) {
    return [
        {
            name: "Yes",
            option: [
                "SellProductOnlyPreferredItems",
                ...regionPrefixes.map((regionPrefix) => `SellProduct${regionPrefix}PriorityRules`),
            ],
            pipeline_override: {
                OutpostTradingConfigurePrioritySession: {
                    custom_action_param: {
                        operation: "configure",
                        enabled: true,
                    },
                },
            },
        },
        {name: "No"},
    ];
}

function buildSelectionStrategyCases() {
    return [
        {
            name: "Rarity",
            label: "$task.OutpostTrading.SelectionStrategyRarity",
            pipeline_override: {
                OutpostTradingConfigureSelectionStrategy: {
                    custom_action_param: {
                        operation: "configure_strategy",
                        strategy: "rarity",
                    },
                },
            },
        },
        {
            name: "Price",
            label: "$task.OutpostTrading.SelectionStrategyPrice",
            pipeline_override: {
                OutpostTradingConfigureSelectionStrategy: {
                    custom_action_param: {
                        operation: "configure_strategy",
                        strategy: "price",
                    },
                },
            },
        },
        {
            name: "Stock",
            label: "$task.OutpostTrading.SelectionStrategyStock",
            pipeline_override: {
                OutpostTradingConfigureSelectionStrategy: {
                    custom_action_param: {
                        operation: "configure_strategy",
                        strategy: "stock",
                    },
                },
            },
        },
    ];
}

function buildOnlyPreferredSwitchCases() {
    return [
        {
            name: "Yes",
            pipeline_override: {
                OutpostTradingConfigurePrioritySession: {
                    custom_action_param: {
                        operation: "configure",
                        enabled: true,
                        only_preferred: true,
                    },
                },
            },
        },
        {name: "No"},
    ];
}

function buildRegionPriorityRuleSwitchCases(regionPrefix) {
    return [
        {
            name: "Yes",
            option: [
                `SellProduct${regionPrefix}PriorityItem1`,
                `SellProduct${regionPrefix}PriorityItem2`,
                `SellProduct${regionPrefix}PriorityItem3`,
                `SellProduct${regionPrefix}PriorityItem4`,
                `SellProduct${regionPrefix}PriorityItem5`,
                `SellProduct${regionPrefix}PriorityItem6`,
            ],
            pipeline_override: {
                [`OutpostTrading${regionPrefix}InitializePrioritySession`]: {
                    custom_action_param: {
                        operation: "reset_preferred",
                        enabled: true,
                    },
                },
            },
        },
        {name: "No"},
    ];
}

function buildReserveRuleSwitchCases() {
    return [
        {
            name: "Yes",
            option: [
                "SellProductReserveItem1",
                "SellProductReserveItem2",
                "SellProductReserveItem3",
                "SellProductReserveItem4",
                "SellProductReserveItem5",
                "SellProductReserveItem6",
            ],
        },
        {name: "No"},
    ];
}

// 生成全局“强制刷新干员缓存”开关；Yes 覆盖完整参数，避免浅合并丢失候选列表。
function buildOperatorRefreshModeCases(locations) {
    const refreshOverride = {
        OutpostTradingInitializeOperatorSession: {
            custom_action_param: {
                operation: "reset",
                mode: "refresh",
            },
        },
        OutpostTradingOperatorCacheReady: {
            custom_recognition_param: buildOperatorRecognitionParam("all", "global", "refresh"),
        },
        OutpostTradingOperatorListScanDone: {
            custom_recognition_param: buildOperatorRecognitionParam("all", "global", "refresh", "scan_done"),
        },
        OutpostTradingOperatorListScanFailed: {
            custom_recognition_param: buildOperatorRecognitionParam("all", "global", "refresh", "error"),
        },
    };
    for (const loc of locations) {
        // 当前干员检查只消费已生成的候选与拥有缓存，不依赖 mode。
        // 不覆盖这两个节点，确保 Win32 / ADB 资源包各自提供的 ROI 始终生效。
        refreshOverride[`OutpostTrading${loc.LocationId}SelectTargetOperator`] = {
            custom_recognition_param: buildOperatorRecognitionParam("target", loc.LocationId, "refresh"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}RetryTargetOperatorAfterScan`] = {
            custom_recognition_param: buildOperatorRecognitionParam("target", loc.LocationId, "refresh", "retry"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}TargetOperatorNotFound`] = {
            custom_recognition_param: buildOperatorRecognitionParam("target", loc.LocationId, "refresh", "not_found"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}TargetOperatorScanFailed`] = {
            custom_recognition_param: buildOperatorRecognitionParam("target", loc.LocationId, "refresh", "error"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}SelectRestoreOperator`] = {
            custom_recognition_param: buildOperatorRecognitionParam("restore", loc.LocationId, "refresh"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}RetryRestoreOperatorAfterScan`] = {
            custom_recognition_param: buildOperatorRecognitionParam("restore", loc.LocationId, "refresh", "retry"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}RestoreOperatorNotFoundAtBottom`] = {
            custom_recognition_param: buildOperatorRecognitionParam("restore", loc.LocationId, "refresh", "not_found"),
        };
        refreshOverride[`OutpostTrading${loc.LocationId}RestoreOperatorScanFailed`] = {
            custom_recognition_param: buildOperatorRecognitionParam("restore", loc.LocationId, "refresh", "error"),
        };
    }
    return [
        {
            name: "No",
        },
        {
            name: "Yes",
            pipeline_override: refreshOverride,
        },
    ];
}

const OPERATOR_REFRESH_MODE_CASES = buildOperatorRefreshModeCases(LOCATIONS);
const SELECTION_STRATEGY_CASES = buildSelectionStrategyCases();
const PRIORITY_RULE_SWITCH_CASES = buildPriorityRuleSwitchCases(REGION_PREFIXES);
const EVEN_SELL_RULE_SWITCH_CASES = buildEvenSellRuleSwitchCases(REGION_PREFIXES);
const ONLY_PREFERRED_SWITCH_CASES = buildOnlyPreferredSwitchCases();
const RESERVE_RULE_SWITCH_CASES = buildReserveRuleSwitchCases();

const SLOT_NUMBERS = [
    1,
    2,
    3,
    4,
    5,
    6,
];

// 槽位选项按编号展开为模板占位字段；未启用行提供空数组，由任务合并去重保留首个非空版本。
function spreadSlotCases(prefix, enabled, build) {
    return Object.fromEntries(
        SLOT_NUMBERS.map((slot) => [
            `${prefix}${slot}`,
            enabled ? build(slot) : [],
        ]),
    );
}

export const outpostTradingTaskRows = LOCATIONS.map((loc, index) => {
    const firstInRegion = LOCATIONS.findIndex((entry) => entry.RegionPrefix === loc.RegionPrefix) === index;
    return {
        RegionPrefix: loc.RegionPrefix,
        SellOptions: SETTLEMENT_REGION_MAP[loc.RegionPrefix],
        TaskOptions: index === 0 ? TASK_OPTIONS : [],
        LocationId: loc.LocationId,
        OnlyPreferredSwitchCases: index === 0 ? ONLY_PREFERRED_SWITCH_CASES : [],
        OperatorRefreshModeCases: index === 0 ? OPERATOR_REFRESH_MODE_CASES : [],
        MinimumUnitPriceDefault: String(MINIMUM_UNIT_PRICE_DEFAULT),
        SelectionStrategyCases: index === 0 ? SELECTION_STRATEGY_CASES : [],
        ...spreadSlotCases("PriorityItemCases", firstInRegion, (slot) =>
            buildPriorityItemCases(loc.RegionPrefix, slot),
        ),
        PriorityRuleSwitchCases: index === 0 ? PRIORITY_RULE_SWITCH_CASES : [],
        RegionPriorityRuleSwitchCases: firstInRegion ? buildRegionPriorityRuleSwitchCases(loc.RegionPrefix) : [],
        EvenSellItemCases: firstInRegion ? buildEvenSellItemCases(loc.RegionPrefix) : [],
        EvenSellRuleSwitchCases: index === 0 ? EVEN_SELL_RULE_SWITCH_CASES : [],
        RegionEvenSellRuleSwitchCases: firstInRegion ? buildRegionEvenSellRuleSwitchCases(loc.RegionPrefix) : [],
        ReserveRuleSwitchCases: index === 0 ? RESERVE_RULE_SWITCH_CASES : [],
        ...spreadSlotCases("ReserveItemCases", index === 0, buildReserveItemCases),
        ...spreadSlotCases("ReserveModeCases", index === 0, buildReserveModeCases),
    };
});

export default outpostTradingTaskRows;
