//go:build integration

package mysql_test

import (
	"fmt"
	"slices"
	"strings"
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

// Segment keys and groups of any length work, next to short ones, and two
// long keys that only differ at the end are two segments.
func TestAutomationStore_LongKeys(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewAutomationStore(s.newDB(t, nil))
		long := strings.Repeat("k", 5000)
		keys := []string{long + "1", long + "2", "short"}
		var cands []automation.Segment
		for _, k := range keys {
			cands = append(cands, automation.Segment{Key: k, Group: long})
		}
		res, err := store.Acquire(t.Context(), "a", "o", cands, 3, time.Minute)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		var got []string
		for _, l := range res.Granted {
			got = append(got, l.Key)
		}
		slices.Sort(got)
		if !slices.Equal(got, keys) {
			t.Fatalf("Acquire granted %d segments, want the three candidates", len(got))
		}
		if lost, err := store.Renew(t.Context(), res.Granted, time.Minute); err != nil || len(lost) != 0 {
			t.Errorf("Renew lost %d, %v", len(lost), err)
		}
		if err := store.Defer(t.Context(), "a", keys[0], time.Minute); err != nil {
			t.Errorf("Defer: %v", err)
		}
		for i, k := range keys {
			d, err := store.DeferredFor(t.Context(), "a", k)
			if err != nil || (d > 0) != (i == 0) {
				t.Errorf("DeferredFor key %d = %v, %v; want only key 0 paused", i, d, err)
			}
		}
		segs, err := store.LoadSegments(t.Context(), "a")
		if err != nil || len(segs) != 3 || segs[0].Key != keys[0] || segs[1].Key != keys[1] || segs[2].Key != keys[2] || segs[0].Group != long {
			t.Errorf("LoadSegments returned %d segments, %v; want the three in key order with their group", len(segs), err)
		}
		if lost, err := store.Release(t.Context(), []automation.ReleaseRequest{{Lease: res.Granted[0]}}); err != nil || len(lost) != 0 {
			t.Errorf("Release lost %d, %v", len(lost), err)
		}
	})
}

// A status whose error is not valid UTF-8 is published with the invalid
// bytes replaced.
func TestAutomationStore_StatusWithInvalidUTF8(t *testing.T) {
	onEachServer(t, func(t *testing.T, s *server) {
		store := mysql.NewAutomationStore(s.newDB(t, nil))
		if err := store.SaveStatus(t.Context(), "a", automation.Status{Owner: "o", LastError: "bad \xff"}, time.Minute); err != nil {
			t.Fatalf("SaveStatus: %v", err)
		}
		if sts, err := store.LoadStatuses(t.Context(), "a"); err != nil || len(sts) != 1 || sts[0].LastError != "bad \uFFFD" {
			t.Fatalf("LoadStatuses = %v, %v", sts, err)
		}
	})
}
