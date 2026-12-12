package meta

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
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
