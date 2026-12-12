package meta

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"lazyfmess/internal/store"
)

func inboxTable(threads ...struct {
	id         int64
	activityMS int64
}) *table.LSTable {
	tbl := &table.LSTable{}
	for _, th := range threads {
		tbl.LSUpdateOrInsertThread = append(tbl.LSUpdateOrInsertThread, &table.LSUpdateOrInsertThread{
			ThreadKey:               th.id,
			ThreadName:              "Chat",
			LastActivityTimestampMs: th.activityMS,
		})
	}
	return tbl
}

func TestSyncInboxBatchesStopsEarlyWhenCaughtUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	batches := []inboxBatch{
		{
			tbl: inboxTable(
				struct{ id, activityMS int64 }{1, 5000},
				struct{ id, activityMS int64 }{2, 4000},
			),
			hasMoreBefore: true,
			minThreadKey:  2,
		},
		{
			tbl: inboxTable(
				struct{ id, activityMS int64 }{3, 3000},
			),
			hasMoreBefore: true,
			minThreadKey:  3,
		},
		{
			tbl: inboxTable(
				struct{ id, activityMS int64 }{4, 2000},
			),
			hasMoreBefore: false,
			minThreadKey:  4,
		},
	}

	calls := 0
	notifies := 0
	fetch := func(_ context.Context) (inboxBatch, error) {
		b := batches[calls]
		calls++
		return b, nil
	}
	if err := syncInboxBatches(ctx, s, fetch, 10, 0, func() { notifies++ }); err != nil {
		t.Fatalf("initial sync: %v", err)
	}
	if calls != 3 || notifies != 3 {
		t.Fatalf("initial sync: calls=%d notifies=%d, want 3/3", calls, notifies)
	}
	if synced, err := s.InboxSynced(ctx); err != nil || !synced {
		t.Fatalf("expected inbox synced, got %v err %v", synced, err)
	}

	calls = 0
	notifies = 0
	if err := syncInboxBatches(ctx, s, fetch, 10, 0, func() { notifies++ }); err != nil {
		t.Fatalf("repeat sync: %v", err)
	}
	if calls != 1 || notifies != 0 {
		t.Fatalf("repeat sync should stop after first unchanged batch: calls=%d notifies=%d", calls, notifies)
	}

	batches[0].tbl = inboxTable(
		struct{ id, activityMS int64 }{1, 6000},
		struct{ id, activityMS int64 }{2, 4000},
	)
	calls = 0
	notifies = 0
	if err := syncInboxBatches(ctx, s, fetch, 10, 0, func() { notifies++ }); err != nil {
		t.Fatalf("updated sync: %v", err)
	}
	if calls != 2 || notifies != 1 {
		t.Fatalf("updated sync should page past changed batch and stop on next unchanged batch: calls=%d notifies=%d", calls, notifies)
	}
}

func TestSyncInboxBatchesDoesNotMarkSyncedOnError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	calls := 0
	fetch := func(_ context.Context) (inboxBatch, error) {
		calls++
		if calls == 1 {
			return inboxBatch{
				tbl:           inboxTable(struct{ id, activityMS int64 }{1, 5000}),
				hasMoreBefore: true,
				minThreadKey:  1,
			}, nil
		}
		return inboxBatch{}, errors.New("network down")
	}
	if err := syncInboxBatches(ctx, s, fetch, 10, 0, nil); err == nil {
		t.Fatal("expected error")
	}
	if synced, err := s.InboxSynced(ctx); err != nil || synced {
		t.Fatalf("failed sync must not mark inbox synced: %v err %v", synced, err)
	}
}

func TestSyncAllThreadsRunsParallelAndRespectsQuota(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	var threads []store.Thread
	for i := int64(1); i <= 6; i++ {
		th := store.Thread{ID: i, Title: fmt.Sprintf("Chat %d", i)}
		if err := s.UpsertThread(ctx, th); err != nil {
			t.Fatalf("UpsertThread: %v", err)
		}
		threads = append(threads, th)
	}

	var inFlight, maxInFlight, totalPages atomic.Int64
	gate := make(chan struct{})
	reached := make(chan struct{}, 3)

	fetcherFor := func(th store.Thread) (pageFetcher, bool, bool) {
		return func(_ context.Context, before int64) (historyPage, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur >= 2 {
				select {
				case reached <- struct{}{}:
				default:
				}
			}
			select {
			case <-gate:
			case <-time.After(15 * time.Millisecond):
			}
			inFlight.Add(-1)
			totalPages.Add(1)
			ts := int64(1000)
			if before > 0 && before < 10000 {
				ts = before - 100
			}
			return historyPage{
				messages: []store.Message{{
					ID:        fmt.Sprintf("t%d-%d", th.ID, ts),
					ThreadID:  th.ID,
					SenderID:  2,
					Text:      "hi",
					Timestamp: time.UnixMilli(ts),
				}},
				before: ts,
				more:   true,
			}, nil
		}, true, true
	}

	go func() {
		<-reached
		close(gate)
	}()

	var lastDone, lastTotal int
	var changedCount int
	err := syncAllThreads(ctx, s, threads, fetcherFor, 3, 5, 7, 0, func(p SyncProgress) {
		if p.Done < lastDone {
			t.Errorf("progress went backwards: %d -> %d", lastDone, p.Done)
		}
		if p.Changed && p.ThreadID != 0 {
			changedCount++
		}
		lastDone, lastTotal = p.Done, p.Total
	})
	if err != nil {
		t.Fatalf("syncAllThreads: %v", err)
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent fetches, maxInFlight=%d", maxInFlight.Load())
	}
	if totalPages.Load() != 7 {
		t.Fatalf("total pages=%d, want exact quota 7", totalPages.Load())
	}
	if changedCount == 0 {
		t.Fatal("expected changed progress reports for synced threads")
	}
	if lastDone != len(threads) || lastTotal != len(threads) {
		t.Fatalf("final progress: %d/%d, want %d/%d", lastDone, lastTotal, len(threads), len(threads))
	}
}

func TestSyncAllThreadsSerializesNonConcurrent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)

	var threads []store.Thread
	for i := int64(1); i <= 4; i++ {
		th := store.Thread{ID: i, Title: fmt.Sprintf("Socket %d", i)}
		if err := s.UpsertThread(ctx, th); err != nil {
			t.Fatalf("UpsertThread: %v", err)
		}
		threads = append(threads, th)
	}

	var inFlight, maxInFlight atomic.Int64
	fetcherFor := func(th store.Thread) (pageFetcher, bool, bool) {
		return func(_ context.Context, _ int64) (historyPage, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			return historyPage{
				messages: []store.Message{{
					ID:        fmt.Sprintf("s%d", th.ID),
					ThreadID:  th.ID,
					SenderID:  2,
					Text:      "hi",
					Timestamp: time.UnixMilli(1000),
				}},
				before: 1000,
				more:   false,
			}, nil
		}, false, true
	}

	if err := syncAllThreads(ctx, s, threads, fetcherFor, 4, 5, 20, 0, nil); err != nil {
		t.Fatalf("syncAllThreads: %v", err)
	}
	if maxInFlight.Load() != 1 {
		t.Fatalf("serial threads ran concurrently: maxInFlight=%d", maxInFlight.Load())
	}
}
