package meta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"

	"lazyfmess/internal/session"
	"lazyfmess/internal/store"
)

const (
	historyPageSize  = 50
	historyWorkers   = 4
	threadBatchDelay = 500 * time.Millisecond
	threadBatchLimit = 40
)

func (c *Client) loadHistoryDevice() error {
	data, err := session.LoadHistoryDevice(c.dataDir)
	if err != nil || data == nil {
		return err
	}
	var device securehistory.Device
	if err := json.Unmarshal(data, &device); err != nil {
		return fmt.Errorf("parse history device: %w", err)
	}
	if device.ID == "" || device.BackupID == "" {
		return nil
	}
	c.historyMu.Lock()
	c.historyDevice = &device
	c.historyMu.Unlock()
	return nil
}

func (c *Client) HasHistoryDevice() bool {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	return c.historyDevice != nil && c.historyDevice.ID != ""
}

func (c *Client) HistoryDevice() *securehistory.Device {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	return c.historyDevice
}

func (c *Client) NeedsHistoryPIN(ctx context.Context) (bool, error) {
	if err := c.waitReady(ctx); err != nil {
		return false, err
	}
	if c.HasHistoryDevice() {
		return false, nil
	}
	_, err := c.mx.GetSecureHistoryClient().GetBackup(ctx)
	if errors.Is(err, securehistory.ErrNoPINBackup) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *Client) UnlockHistory(ctx context.Context, pin string) error {
	if err := c.waitReady(ctx); err != nil {
		return err
	}
	if c == nil || c.mx == nil {
		return fmt.Errorf("unlock history: client is nil")
	}
	if c.device == nil || c.device.IdentityKey == nil {
		return fmt.Errorf("unlock history: e2ee device is not ready")
	}
	if c.HasHistoryDevice() {
		return nil
	}
	history := c.mx.GetSecureHistoryClient()
	backup, err := history.GetBackup(ctx)
	if err != nil {
		return fmt.Errorf("get history backup: %w", err)
	}
	recovery, err := history.RecoverPIN(ctx, backup, []byte(pin))
	if err != nil {
		return fmt.Errorf("recover history pin: %w", err)
	}
	virtual, err := history.GetVirtualDevice(ctx, backup, c.AccountID(), recovery.Code)
	if err != nil {
		return fmt.Errorf("get virtual history device: %w", err)
	}
	epochs, err := virtual.DeriveEpochs()
	if err != nil {
		return fmt.Errorf("derive history epochs: %w", err)
	}
	enrollment, err := virtual.PrepareDevice(backup.ID, history.RegistrationID, c.device.IdentityKey, epochs)
	if err != nil {
		return fmt.Errorf("prepare history device: %w", err)
	}
	device, err := history.AddDevice(ctx, enrollment)
	if err != nil {
		return fmt.Errorf("add history device: %w", err)
	}
	return c.saveHistoryDevice(device)
}

func (c *Client) saveHistoryDevice(device *securehistory.Device) error {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	return c.saveHistoryDeviceLocked(device)
}

func (c *Client) saveHistoryDeviceLocked(device *securehistory.Device) error {
	if device == nil || device.ID == "" {
		return nil
	}
	data, err := json.Marshal(device)
	if err != nil {
		return fmt.Errorf("marshal history device: %w", err)
	}
	if err := session.SaveHistoryDevice(c.dataDir, data); err != nil {
		return err
	}
	c.historyDevice = device
	return nil
}

func (c *Client) applyHistoryEpochs(epochs *securehistory.EpochDerivationSet) (*securehistory.Device, error) {
	c.historyMu.Lock()
	defer c.historyMu.Unlock()
	if c.historyDevice == nil || c.historyDevice.ID == "" {
		return nil, errNoHistoryDevice
	}
	allKnown := true
	for _, edge := range epochs.Edges {
		if _, ok := c.historyDevice.Epochs[edge.To.ID]; !ok {
			allKnown = false
			break
		}
	}
	if allKnown {
		return c.historyDevice, nil
	}
	updated, err := c.historyDevice.WithEpochs(epochs)
	if err != nil {
		return nil, fmt.Errorf("apply history epochs: %w", err)
	}
	if err := c.saveHistoryDeviceLocked(updated); err != nil {
		return nil, err
	}
	return updated, nil
}

type inboxBatch struct {
	tbl           *table.LSTable
	hasMoreBefore bool
	minThreadKey  int64
}

type inboxBatchFetcher func(ctx context.Context) (inboxBatch, error)

func (c *Client) SyncInboxThreads(ctx context.Context, s *store.Store, onBatch func()) error {
	if err := c.waitReady(ctx); err != nil {
		return err
	}
	if c == nil || c.mx == nil || s == nil {
		return nil
	}
	fetch := func(ctx context.Context) (inboxBatch, error) {
		keyStore, tbl, err := c.mx.FetchMoreThreads(ctx, 1)
		if err != nil {
			return inboxBatch{}, fmt.Errorf("fetch more threads: %w", err)
		}
		b := inboxBatch{tbl: tbl}
		if keyStore != nil {
			b.hasMoreBefore = keyStore.HasMoreBefore
			b.minThreadKey = keyStore.MinThreadKey
		}
		return b, nil
	}
	return syncInboxBatches(ctx, s, fetch, threadBatchLimit, threadBatchDelay, onBatch)
}

func syncInboxBatches(ctx context.Context, s *store.Store, fetch inboxBatchFetcher, limit int, delay time.Duration, onBatch func()) error {
	inboxSynced, err := s.InboxSynced(ctx)
	if err != nil {
		return err
	}
	known, err := s.ThreadActivity(ctx)
	if err != nil {
		return err
	}
	var prevMin int64
	for batch := 0; batch < limit; batch++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if batch > 0 && delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		b, err := fetch(ctx)
		if err != nil {
			return err
		}
		if b.tbl == nil {
			break
		}
		if err := ApplyTable(ctx, s, b.tbl); err != nil {
			return err
		}
		changed, err := recordInboxBatchUpdates(ctx, s, b.tbl, known)
		if err != nil {
			return err
		}
		if changed && onBatch != nil {
			onBatch()
		}
		if inboxSynced && !changed {
			return nil
		}
		if !b.hasMoreBefore || b.minThreadKey == prevMin {
			break
		}
		prevMin = b.minThreadKey
	}
	if !inboxSynced {
		return s.SetInboxSynced(ctx, true)
	}
	return nil
}

func recordInboxBatchUpdates(ctx context.Context, s *store.Store, tbl *table.LSTable, known map[int64]int64) (bool, error) {
	changed := false
	check := func(id, activityMS int64) {
		if id == 0 {
			return
		}
		prev, ok := known[id]
		if !ok || activityMS > prev {
			changed = true
			known[id] = max(prev, activityMS)
		}
	}
	for _, hybrid := range tbl.LSVerifyHybridThreadExists {
		if hybrid != nil {
			check(hybrid.ThreadJID, hybrid.LastActivityTimestampMS)
		}
	}
	for _, thread := range tbl.LSDeleteThenInsertThread {
		if thread == nil {
			continue
		}
		id, err := resolveThreadKey(ctx, s, thread.ThreadKey)
		if err != nil {
			return false, err
		}
		check(id, thread.LastActivityTimestampMs)
	}
	for _, thread := range tbl.LSUpdateOrInsertThread {
		if thread == nil {
			continue
		}
		id, err := resolveThreadKey(ctx, s, thread.ThreadKey)
		if err != nil {
			return false, err
		}
		check(id, thread.LastActivityTimestampMs)
	}
	return changed, nil
}

func (c *Client) historyFetcher(s *store.Store, thread store.Thread) (pageFetcher, bool, bool) {
	if !table.ThreadType(thread.ThreadType).IsWhatsApp() {
		return c.socketPages(s, thread), false, true
	}
	if !c.HasHistoryDevice() {
		return nil, true, false
	}
	return c.encryptedPages(thread), true, true
}

func (c *Client) SyncThreadHistory(ctx context.Context, s *store.Store, thread store.Thread) error {
	if err := c.waitReady(ctx); err != nil {
		return err
	}
	if c == nil || s == nil || thread.ID == 0 {
		return nil
	}
	fetch, _, ok := c.historyFetcher(s, thread)
	if !ok {
		return nil
	}
	res, err := syncHistory(ctx, s, thread, fetch, historyPagesPerChat, historyPageDelay, nil)
	return historyError(thread, res, err)
}

type SyncProgress struct {
	Done     int
	Total    int
	ThreadID int64
	Changed  bool
}

func (c *Client) SyncAllHistory(ctx context.Context, s *store.Store, progress func(SyncProgress)) error {
	if err := c.waitReady(ctx); err != nil {
		return err
	}
	threads, err := s.ListThreads(ctx)
	if err != nil {
		return err
	}
	return syncAllThreads(
		ctx,
		s,
		threads,
		func(t store.Thread) (pageFetcher, bool, bool) { return c.historyFetcher(s, t) },
		historyWorkers,
		historyPagesPerChat,
		historyPagesPerRun,
		historyPageDelay,
		progress,
	)
}

type pageQuota struct {
	mu        sync.Mutex
	remaining int
}

func (q *pageQuota) take() bool {
	if q == nil {
		return true
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.remaining <= 0 {
		return false
	}
	q.remaining--
	return true
}

func (q *pageQuota) exhausted() bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.remaining <= 0
}

func syncAllThreads(
	ctx context.Context,
	s *store.Store,
	threads []store.Thread,
	fetcherFor func(store.Thread) (pageFetcher, bool, bool),
	workers int,
	pagesPerChat int,
	pagesPerRun int,
	delay time.Duration,
	progress func(SyncProgress),
) error {
	if len(threads) == 0 {
		if progress != nil {
			progress(SyncProgress{})
		}
		return nil
	}
	if workers < 1 {
		workers = 1
	}
	if progress != nil {
		progress(SyncProgress{Total: len(threads)})
	}
	type threadJob struct {
		thread store.Thread
		fetch  pageFetcher
	}
	var parallel, serial []threadJob
	var skipped int
	for _, t := range threads {
		fetch, concurrent, ok := fetcherFor(t)
		if !ok {
			skipped++
			continue
		}
		job := threadJob{thread: t, fetch: fetch}
		if concurrent {
			parallel = append(parallel, job)
		} else {
			serial = append(serial, job)
		}
	}
	quota := &pageQuota{remaining: pagesPerRun}
	var progressMu sync.Mutex
	completed := skipped
	reportProgress := func(threadID int64, changed bool) {
		progressMu.Lock()
		completed++
		done := completed
		if progress != nil {
			progress(SyncProgress{Done: done, Total: len(threads), ThreadID: threadID, Changed: changed})
		}
		progressMu.Unlock()
	}
	if skipped > 0 && progress != nil {
		progressMu.Lock()
		progress(SyncProgress{Done: completed, Total: len(threads)})
		progressMu.Unlock()
	}
	var errMu sync.Mutex
	var errs []error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		errs = append(errs, err)
		errMu.Unlock()
	}
	runJob := func(job threadJob) bool {
		if ctx.Err() != nil || quota.exhausted() {
			return false
		}
		res, err := syncHistory(ctx, s, job.thread, job.fetch, pagesPerChat, delay, quota)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		recordErr(historyError(job.thread, res, err))
		reportProgress(job.thread.ID, res.pages > 0)
		if res.pages > 0 && delay > 0 && !quota.exhausted() {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		return true
	}
	var wg sync.WaitGroup
	if len(parallel) > 0 {
		jobs := make(chan threadJob, len(parallel))
		for _, job := range parallel {
			jobs <- job
		}
		close(jobs)
		n := min(workers, len(parallel))
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for job := range jobs {
					if !runJob(job) {
						return
					}
				}
			}()
		}
	}
	if len(serial) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, job := range serial {
				if !runJob(job) {
					return
				}
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if progress != nil {
		progress(SyncProgress{Done: len(threads), Total: len(threads)})
	}
	return errors.Join(errs...)
}

func historyError(thread store.Thread, res historyResult, err error) error {
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	if res.failed > 0 {
		errs = append(errs, fmt.Errorf("%d messages could not be decrypted", res.failed))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("chat %d (%s): %w", thread.ID, thread.Title, errors.Join(errs...))
}
