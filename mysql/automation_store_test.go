//go:build integration

package mysql_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/terraskye/eventsourcing/automation"
	"github.com/terraskye/eventsourcing/automation/automationtest"
	"github.com/terraskye/eventsourcing/mysql"
)

// The store upholds the automation.Store contract.
func TestAutomationStoreAcceptance(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		automationtest.StoreAcceptanceTest(t, mysql.NewAutomationStore(s.newDB(t, nil)))
	})
}

// Instances that acquire, renew, release and publish their status at once
// get no deadlock errors, and no segment is granted to two of them.
func TestAutomationStore_ConcurrentInstances(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewAutomationStore(s.newDB(t, nil))
		const instances, segments = 6, 20
		for round := range 8 {
			name := fmt.Sprintf("round-%d", round)
			var (
				wg      sync.WaitGroup
				mu      sync.Mutex
				holders = map[string]string{}
			)
			for i := range instances {
				wg.Add(1)
				go func() {
					defer wg.Done()
					owner := fmt.Sprintf("instance-%d", i)
					cands := make([]automation.Segment, segments)
					for k := range cands { // each instance in an order of its own
						n := (k*7 + i*3) % segments
						cands[k] = automation.Segment{Key: fmt.Sprintf("key-%02d", n), Group: fmt.Sprintf("group-%d", n%3)}
					}
					if err := store.SaveStatus(t.Context(), name, automation.Status{Owner: owner}, time.Minute); err != nil {
						t.Errorf("SaveStatus: %v", err)
					}
					res, err := store.Acquire(t.Context(), name, owner, cands, segments/instances+1, time.Minute)
					if err != nil {
						t.Errorf("Acquire: %v", err)
						return
					}
					mu.Lock()
					for _, l := range res.Granted {
						if other, ok := holders[l.Key]; ok {
							t.Errorf("%s granted to %s and %s", l.Key, other, owner)
						}
						holders[l.Key] = owner
					}
					mu.Unlock()
					if lost, err := store.Renew(t.Context(), res.Granted, time.Minute); err != nil || len(lost) != 0 {
						t.Errorf("Renew lost %v, %v", lost, err)
					}
					if err := store.Defer(t.Context(), name, "new-"+owner, time.Minute); err != nil {
						t.Errorf("Defer: %v", err)
					}
				}()
			}
			wg.Wait()
			if len(holders) != segments {
				t.Fatalf("%d segments granted, want all %d", len(holders), segments)
			}
		}
	})
}
