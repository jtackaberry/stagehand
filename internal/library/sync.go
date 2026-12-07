package library

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
)

// fullRefreshOverlap is how far before a full refresh began its watermark is set.
//
// A provider that needs a full refresh hands back no watermark, so one has to be made up, and
// the providers differ in how far their change feeds lag our clock (TVmaze's is cached for up
// to an hour). Two hours covers the slowest. The cost of erring this way is a few series looked
// at twice next time, while erring the other way loses a change for good.
const fullRefreshOverlap = 2 * time.Hour

// SyncResult is what a metadata sync did, per provider.
type SyncResult struct {
	Providers []ProviderSync `json:"providers"`
}

// Err reports the providers whose sync didn't complete, or nil when every one did.
func (r SyncResult) Err() error {
	var incomplete []string
	for _, p := range r.Providers {
		if p.Error != "" {
			incomplete = append(incomplete, p.Error)
		}
	}
	if len(incomplete) == 0 {
		return nil
	}
	return fmt.Errorf("sync incomplete: %s", strings.Join(incomplete, "; "))
}

// ProviderSync is one provider's part of a sync.
type ProviderSync struct {
	Provider string `json:"provider"`
	// Full is set when the provider couldn't say what changed, so every series it knows was
	// refreshed.
	Full bool `json:"full,omitempty"`
	// Changed counts the subscribed series the provider flagged.
	Changed int `json:"changed"`
	// Failed names the flagged series that didn't refresh with this provider's data, which
	// holds its watermark back.
	Failed []string `json:"failed,omitempty"`
	// Skipped names flagged series that can't be refreshed at all: the preferred provider no
	// longer knows them, or isn't enabled. They don't hold the watermark back, since no retry
	// can help, and letting them would make every sync a full refresh until the user steps in.
	Skipped []string `json:"skipped,omitempty"`
	// Error is why the sync didn't complete, empty when it did, and names the provider. Only a
	// completed sync moves the watermark.
	Error string `json:"error,omitempty"`
}

// Sync refreshes the series each enabled provider reports as changed since its last sync.
//
// A provider's watermark only advances when every series it flagged refreshed, so a sync that
// fails partway looks at the same window again next time. Refreshes are idempotent, so that
// costs a few requests, where advancing past a failed series would lose its changes for good.
// A series flagged by several providers is refreshed once, from all of them, as any refresh is.
//
// The future's value says what was done, including which providers didn't complete (see
// SyncResult.Err). The operation itself only fails when it couldn't sync at all, so that a
// partial sync's account of itself isn't lost with the error.
func (l *Library) Sync() *task.Future[SyncResult] {
	return task.Start(l.tasks, task.KindSync, "sync", l.sync)
}

func (l *Library) sync(ctx context.Context, em task.Emitter) (SyncResult, error) {
	all, err := l.store.ListSeries(ctx)
	if err != nil {
		return SyncResult{}, err
	}
	names := make(map[int64]string, len(all))
	// Each provider's ids for the subscribed series, to map its change feed onto them.
	known := map[string]map[string]int64{}
	for _, s := range all {
		names[s.ID] = s.Name
		for p, id := range s.Providers {
			if known[p] == nil {
				known[p] = map[string]int64{}
			}
			known[p][id] = s.ID
		}
	}

	type pending struct {
		result    ProviderSync
		flagged   []int64
		watermark time.Time
	}
	started := l.opts.Now()
	var syncs []*pending
	for _, name := range l.providers.Names() {
		ps := &pending{result: ProviderSync{Provider: name}}
		syncs = append(syncs, ps)
		flagged, watermark, full, err := l.changes(ctx, name, known[name], started)
		if err != nil {
			log.Info("couldn't ask a provider what changed", "provider", name, "error", err)
			// Provider errors name the provider already, and the store's errors here do too.
			ps.result.Error = err.Error()
		}
		ps.flagged, ps.watermark, ps.result.Full = flagged, watermark, full
		ps.result.Changed = len(ps.flagged)
	}

	// Each series once, however many providers flagged it.
	var queue []int64
	for _, ps := range syncs {
		for _, id := range ps.flagged {
			if !slices.Contains(queue, id) {
				queue = append(queue, id)
			}
		}
	}
	slices.Sort(queue)
	type outcome struct {
		err error
		// missing names the secondary providers whose data the refresh went without.
		missing []string
	}
	outcomes := map[int64]outcome{}
	refreshed := 0
	for i, id := range queue {
		if err := ctx.Err(); err != nil {
			return SyncResult{}, err
		}
		em.Progress(int64(i), int64(len(queue)), "refreshing "+names[id])
		missing, err := l.refresh(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			// Unsubscribed since the sync began, so there's nothing to refresh.
			log.Debug("series gone before its sync refresh", "series", id)
		case err != nil:
			log.Warn("refresh failed", "series", id, "name", names[id], "error", err)
			em.Log(fmt.Sprintf("%s: %v", names[id], err))
		default:
			refreshed++
		}
		outcomes[id] = outcome{err, missing}
	}
	em.Progress(int64(len(queue)), int64(len(queue)), "")
	// Cancelled during the last refresh: say so, rather than recording outcomes the
	// cancellation decided.
	if err := ctx.Err(); err != nil {
		return SyncResult{}, err
	}

	var res SyncResult
	for _, ps := range syncs {
		for _, id := range ps.flagged {
			o := outcomes[id]
			switch {
			case errors.Is(o.err, store.ErrNotFound):
			case errors.Is(o.err, provider.ErrNotFound), errors.Is(o.err, errPreferredDisabled):
				ps.result.Skipped = append(ps.result.Skipped, names[id])
			case o.err != nil, slices.Contains(o.missing, ps.result.Provider):
				// A refresh succeeds without a secondary provider's data, but this provider
				// flagged the series for what it has, so without it the change is unseen.
				ps.result.Failed = append(ps.result.Failed, names[id])
			}
		}
		if len(ps.result.Skipped) > 0 {
			log.Info("series can't be refreshed, so they don't hold the sync back", "provider", ps.result.Provider,
				"series", strings.Join(ps.result.Skipped, ", "))
		}
		if ps.result.Error == "" && len(ps.result.Failed) > 0 {
			ps.result.Error = fmt.Sprintf("%s: %d of %d series failed to refresh", ps.result.Provider,
				len(ps.result.Failed), len(ps.flagged))
		}
		if ps.result.Error == "" {
			if err := l.store.RecordSyncSuccess(ctx, ps.result.Provider, ps.watermark, l.opts.Now()); err != nil {
				ps.result.Error = err.Error()
			}
		}
		if ps.result.Error == "" {
			log.Debug("provider synced", "provider", ps.result.Provider, "changed", ps.result.Changed,
				"full", ps.result.Full, "watermark", ps.watermark)
		}
		res.Providers = append(res.Providers, ps.result)
	}
	// Last, so a long wait on artwork can't hold the watermarks back.
	justRefreshed := map[int64]bool{}
	for id, o := range outcomes {
		justRefreshed[id] = o.err == nil
	}
	l.fillMissingArtwork(ctx, em, all, justRefreshed)
	log.Info("metadata sync finished", "flagged", len(queue), "refreshed", refreshed)
	return res, nil
}

// changes asks one provider what changed since its last sync, recording the attempt, and
// reports which subscribed series it flagged and the watermark that refreshing them earns.
func (l *Library) changes(ctx context.Context, name string, known map[string]int64, started time.Time) (
	flagged []int64, watermark time.Time, full bool, err error) {
	p, err := l.providers.ByName(name)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	state, err := l.store.ProviderState(ctx, name)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if err := l.store.RecordSyncAttempt(ctx, name, started); err != nil {
		return nil, time.Time{}, false, err
	}
	ids, next, err := p.ChangedSince(ctx, state.Watermark)
	switch {
	case errors.Is(err, provider.ErrFullRefreshRequired):
		for _, id := range known {
			flagged = append(flagged, id)
		}
		if state.LastSuccess.IsZero() {
			log.Info("refreshing every series from a provider never synced", "provider", name, "series", len(known))
		} else {
			log.Info("refreshing every series from a provider", "provider", name, "series", len(known),
				"last_synced", state.LastSuccess)
		}
		return flagged, started.Add(-fullRefreshOverlap), true, nil
	case err != nil:
		return nil, time.Time{}, false, err
	}
	// The feed covers the provider's whole catalogue, so most of what it names isn't ours.
	for _, id := range ids {
		if sid, ok := known[id]; ok {
			flagged = append(flagged, sid)
		}
	}
	log.Debug("provider changes", "provider", name, "since", state.Watermark, "reported", len(ids),
		"subscribed", len(flagged))
	return flagged, next, false, nil
}
