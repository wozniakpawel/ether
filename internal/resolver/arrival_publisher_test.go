package resolver

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/braedonsaunders/ether/internal/core"
)

// A source can hand over its rows one by one while the database takes no
// writes. They wait together and are written in one go.
func TestArrivalPublisherTakesEverythingThatWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var a arrivalPublisher
		held := make(chan struct{})
		var writes [][]core.Release
		publish := func(rows []core.Release) {
			<-held
			writes = append(writes, rows)
		}
		var want []string
		for i := range 100 {
			id := fmt.Sprint(i)
			want = append(want, id)
			a.add([]core.Release{{ID: id}}, publish)
			synctest.Wait()
		}
		close(held)
		a.wg.Wait()
		var got []string
		for _, rows := range writes {
			for _, r := range rows {
				got = append(got, r.ID)
			}
		}
		if len(writes) != 2 || !slices.Equal(got, want) {
			t.Fatalf("%d writes of %v", len(writes), got)
		}
	})
}
