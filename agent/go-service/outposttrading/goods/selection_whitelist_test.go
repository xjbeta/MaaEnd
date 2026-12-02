package goods

import (
	"testing"

	sellstrategy "github.com/MaaXYZ/MaaEnd/agent/go-service/outposttrading/goods/strategy"
)

func whitelistFixture(t *testing.T, whitelist []string, strategy sellstrategy.Kind, minimumPrice int) {
	t.Helper()
	resetReserveSession()
	prioritySelectionMu.Lock()
	prioritySelection = newPrioritySelectionSessionState()
	prioritySelection.Strategy = strategy
	prioritySelection.MinimumUnitPrice = minimumPrice
	prioritySelectionMu.Unlock()
	if len(whitelist) > 0 {
		configureEvenSell(true)
		for _, itemID := range whitelist {
			registerEvenSellItem(itemID)
		}
	}
}

func whitelistGroups() []itemPriorityGroup {
	return []itemPriorityGroup{
		{ItemID: "item_A", Rarity: 4, UnitPrice: 70},
		{ItemID: "item_B", Rarity: 4, UnitPrice: 54},
		{ItemID: "item_C", Rarity: 2, UnitPrice: 2},
	}
}

func whitelistObservations(stock map[string]int64) map[string]sellstrategy.Candidate {
	observations := map[string]sellstrategy.Candidate{}
	for _, group := range whitelistGroups() {
		observations[group.ItemID] = sellstrategy.Candidate{
			ItemID:     group.ItemID,
			Stock:      stock[group.ItemID],
			StockKnown: true,
			Rarity:     group.Rarity,
			UnitPrice:  group.UnitPrice,
		}
	}
	return observations
}

func TestSelectGoodsTargetWhitelistOnlyLimitsCandidates(t *testing.T) {
	stock := map[string]int64{"item_A": 5000, "item_B": 80000, "item_C": 90000}

	// 白名单内按库存挑：B 的库存最高。
	whitelistFixture(t, []string{"item_A", "item_B"}, sellstrategy.KindStock, 10)
	picked, _ := selectGoodsTarget("loc1", whitelistGroups(), priorityPolicySnapshot(), whitelistObservations(stock))
	if picked != "item_B" {
		t.Fatalf("whitelist should pick item_B by stock, got %q", picked)
	}

	// 白名单外的 item_C 库存最高也不能选。
	whitelistFixture(t, []string{"item_A", "item_B"}, sellstrategy.KindStock, 10)
	stock["item_A"] = 1000
	picked, _ = selectGoodsTarget("loc2", whitelistGroups(), priorityPolicySnapshot(), whitelistObservations(stock))
	if picked != "item_B" {
		t.Fatalf("item_C outside whitelist must never be picked, got %q", picked)
	}

	// 策略不被白名单改写：稀有度优先时选稀有度最高的 item_A。
	whitelistFixture(t, []string{"item_A", "item_B"}, sellstrategy.KindRarity, 10)
	stock["item_A"] = 1000
	picked, _ = selectGoodsTarget("loc3", whitelistGroups(), priorityPolicySnapshot(), whitelistObservations(stock))
	if picked != "item_A" {
		t.Fatalf("whitelist must not override rarity strategy, got %q", picked)
	}

	// 最低单价门槛仍然生效：白名单只勾单价 2 的 item_C。
	whitelistFixture(t, []string{"item_C"}, sellstrategy.KindStock, 10)
	picked, _ = selectGoodsTarget("loc4", whitelistGroups(), priorityPolicySnapshot(), whitelistObservations(stock))
	if picked != "" {
		t.Fatalf("minimum unit price should still filter item_C, got %q", picked)
	}
}
