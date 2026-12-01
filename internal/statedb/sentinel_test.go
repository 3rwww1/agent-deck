package statedb

import (
	"reflect"
	"testing"
	"time"
)

func TestMessagingMigrate_CreatesSentinelScans(t *testing.T) {
	assertSchemaStableAcrossMigrate(t, map[string][]string{
		"sentinel_scans": {"idx_sentinel_scans_pending", "sentinel_scans"},
	})
}

func TestSentinelScans_RepeatedInsertIsANoOp(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	scan := &SentinelScanRow{SessionID: "agent", TranscriptPath: "/tmp/t.jsonl", Offset: 120, Status: SentinelScanPending, CreatedAt: at, UpdatedAt: at}
	for i := 0; i < 2; i++ {
		if err := db.InsertSentinelScan(scan); err != nil {
			t.Fatalf("InsertSentinelScan #%d: %v", i+1, err)
		}
	}
	other := *scan
	other.Offset, other.CreatedAt, other.UpdatedAt = 480, at.Add(time.Second), at.Add(time.Second)
	if err := db.InsertSentinelScan(&other); err != nil {
		t.Fatal(err)
	}
	got, err := db.ListPendingSentinelScans()
	if err != nil {
		t.Fatalf("ListPendingSentinelScans: %v", err)
	}
	if want := []SentinelScanRow{*scan, other}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pending = %+v, want %+v", got, want)
	}
}

// Two drains can race on one row; only the one that flips it applies the state.
func TestSentinelScans_PendingTurnsDoneOnce(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	scan := &SentinelScanRow{SessionID: "agent", TranscriptPath: "/tmp/t.jsonl", Offset: 120, Status: SentinelScanPending, CreatedAt: at, UpdatedAt: at}
	if err := db.InsertSentinelScan(scan); err != nil {
		t.Fatal(err)
	}
	later := at.Add(time.Minute)
	for i, want := range []bool{true, false} {
		changed, err := db.MarkSentinelScanDone(scan.SessionID, scan.TranscriptPath, scan.Offset, later)
		if err != nil {
			t.Fatalf("MarkSentinelScanDone #%d: %v", i+1, err)
		}
		if changed != want {
			t.Fatalf("MarkSentinelScanDone #%d changed = %v, want %v", i+1, changed, want)
		}
	}
	if got, err := db.ListPendingSentinelScans(); err != nil || len(got) != 0 {
		t.Fatalf("pending after done = %+v, %v", got, err)
	}
	if err := db.InsertSentinelScan(scan); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.ListPendingSentinelScans(); len(got) != 0 {
		t.Fatalf("a repeated insert re-opened a done row: %+v", got)
	}
}

// A lifecycle hook drains only its own session's rows, so a slow transcript never stalls another session's hook.
func TestSentinelScans_ListPendingForOneSession(t *testing.T) {
	db := newTestDB(t)
	at := time.UnixMilli(1_780_000_000_000)
	for _, r := range []SentinelScanRow{
		{SessionID: "s-1", TranscriptPath: "/t/a.jsonl", Offset: 10, Status: SentinelScanPending, CreatedAt: at.Add(time.Second), UpdatedAt: at},
		{SessionID: "s-2", TranscriptPath: "/t/b.jsonl", Offset: 5, Status: SentinelScanPending, CreatedAt: at, UpdatedAt: at},
		{SessionID: "s-1", TranscriptPath: "/t/a.jsonl", Offset: 3, Status: SentinelScanPending, CreatedAt: at, UpdatedAt: at},
		{SessionID: "s-1", TranscriptPath: "/t/a.jsonl", Offset: 1, Status: SentinelScanPending, CreatedAt: at, UpdatedAt: at},
	} {
		if err := db.InsertSentinelScan(&r); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := db.MarkSentinelScanDone("s-1", "/t/a.jsonl", 1, at); err != nil || !ok {
		t.Fatalf("MarkSentinelScanDone = %v, %v", ok, err)
	}
	got, err := db.ListPendingSentinelScansFor("s-1")
	if err != nil {
		t.Fatalf("ListPendingSentinelScansFor: %v", err)
	}
	var offsets []int64
	for _, r := range got {
		if r.SessionID != "s-1" {
			t.Fatalf("row of another session listed: %+v", r)
		}
		offsets = append(offsets, r.Offset)
	}
	if !reflect.DeepEqual(offsets, []int64{3, 10}) {
		t.Fatalf("offsets = %v, want [3 10] oldest first", offsets)
	}
	if all, err := db.ListPendingSentinelScans(); err != nil || len(all) != 3 {
		t.Fatalf("ListPendingSentinelScans = %+v, %v; want every session's 3 pending rows", all, err)
	}
}
