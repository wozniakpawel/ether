package personalize

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A row the owner placed (here Trending; Ether picks Popular) and a row Ether chose for a
// "Picked by Ether" slot both carry their page row id; only the second is
// marked Picked, so apps can tell the owner's rows from Ether's picks.
func TestPickedByEtherRowsAreMarkedPicked(t *testing.T) {
	placed := prow(KindTrending, core.PlacementPinned, 1)
	picked := prow(KindPickedByEther, core.PlacementAuto, 0)
	page := core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{placed, picked}}
	plan := compilePage(page, true, 1, nil)
	trending := pageServedRow("home.trending", KindTrending, 12)
	popular := pageServedRow("home.popular", KindPopular, 12)
	rows := arrangeListRows([]core.HomeRow{trending, popular}, plan, 1, core.HubContext{}, nil, nil)
	seen := map[string]core.HomeRow{}
	for _, row := range rows {
		if !row.Hidden {
			seen[row.Kind] = row
		}
	}
	if row, ok := seen[KindTrending]; !ok || row.RowID != placed.ID || row.Picked {
		t.Fatalf("placed row: ok=%v rowID=%q picked=%v", ok, row.RowID, row.Picked)
	}
	if row, ok := seen[KindPopular]; !ok || row.RowID != picked.ID || !row.Picked {
		t.Fatalf("picked row: ok=%v rowID=%q picked=%v", ok, row.RowID, row.Picked)
	}
	for _, row := range seen {
		if got := presentationFor(row, nil, 0, ""); got.Picked != row.Picked || got.RowID != row.RowID {
			t.Fatalf("presentation of %s: picked=%v rowID=%q", row.Kind, got.Picked, got.RowID)
		}
	}
}
