package state

import (
	"testing"
	"time"
)

func TestStorePublishAndLatest(t *testing.T) {
	store := NewStore()
	if _, ok := store.Latest(); ok {
		t.Fatal("a fresh store must report no snapshot")
	}
	if store.Seq() != 0 {
		t.Fatalf("seq = %d, want 0", store.Seq())
	}

	store.Publish(Snapshot{Time: time.Unix(1, 0), Mode: ModeAutoPending})
	snap, ok := store.Latest()
	if !ok || snap.Mode != ModeAutoPending {
		t.Fatalf("unexpected snapshot: %+v ok=%v", snap, ok)
	}
	if store.Seq() != 1 {
		t.Fatalf("seq = %d, want 1", store.Seq())
	}

	store.Publish(Snapshot{Time: time.Unix(2, 0), Mode: ModeManual})
	snap, _ = store.Latest()
	if snap.Mode != ModeManual || store.Seq() != 2 {
		t.Fatalf("store did not advance: %+v seq=%d", snap, store.Seq())
	}
}

func TestNilStoreIsSafe(t *testing.T) {
	var store *Store
	store.Publish(Snapshot{})
	if _, ok := store.Latest(); ok {
		t.Fatal("nil store must report no snapshot")
	}
	if store.Seq() != 0 {
		t.Fatal("nil store seq must be 0")
	}
}

func TestModeManual(t *testing.T) {
	if !ModeManual.Manual() {
		t.Error("ModeManual must report manual")
	}
	for _, mode := range []Mode{ModeAutoPending, ModeAutoIncomplete, ModeAutoFallback, ModeStarting} {
		if mode.Manual() {
			t.Errorf("%q must not report manual", mode)
		}
	}
}

func TestDriftCountsTotal(t *testing.T) {
	counts := DriftCounts{Added: 1, Missing: 2, Replaced: 3, Reclassified: 4, Changed: 5, Incomplete: 6}
	if got := counts.Total(); got != 21 {
		t.Fatalf("Total = %d, want 21", got)
	}
}
