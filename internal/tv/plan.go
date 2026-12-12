package tv

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
)

// ExistingEpisode is a stored episode as the merge planner sees it: the row, what each provider
// called it last time, and whether it has candidates worth remembering.
type ExistingEpisode struct {
	Episode
	// Providers maps provider name to that provider's episode id.
	Providers map[string]string
	// HasCandidateState is set when any of the episode's candidates has a disposition other
	// than pending, or is pinned. A rejected candidate is knowledge: forgetting it means
	// downloading the same wrong file again. A pin is the user's choice.
	HasCandidateState bool
}

// HasLocalState reports whether the row holds anything a refresh can't recreate, which decides
// whether losing it from the provider data means orphaning it or deleting it.
func (e *ExistingEpisode) HasLocalState() bool {
	return e.Status != StatusNone || e.Filename != "" || e.HasCandidateState
}

// EpisodePlan says how a refresh maps onto the stored episodes. It's computed before anything
// is written, so it only describes what happened if the refresh that produced it succeeded.
type EpisodePlan struct {
	Update []EpisodeUpdate
	Insert []EpisodeInsert
	// Orphan lists rows with local state that no provider lists any more. They're kept and
	// marked rather than deleted.
	Orphan []int64
	// Delete lists rows no provider lists any more and that hold nothing worth keeping.
	Delete []int64
	// Dropped counts groups with no member from the preferred provider. Numbering comes from
	// that provider, so there's no slot to store them in.
	Dropped int
	// Duplicates holds preferred-provider episodes discarded because another episode from the
	// same provider claimed the same code and won.
	Duplicates []ProviderEpisode
}

// EpisodeUpdate replaces an existing row's content, possibly moving it to a new slot.
type EpisodeUpdate struct {
	ID int64
	// Episode is the merged content at the row's new slot. Its local state fields are unset and
	// must not be written. Conflicted comes from the group, and is only meaningful when the
	// refresh carries a verdict.
	Episode Episode
	Members []ProviderEpisode
	// Claims is the disagreement behind a conflicted episode, see EpisodeGroup.
	Claims []ProviderEpisode
	// PrevSeason and PrevEpisode are the slot the row had before.
	PrevSeason, PrevEpisode int
	// WasOrphaned is set when a provider lists the episode again after it had been orphaned.
	WasOrphaned bool
}

// Renumbered reports whether the update moves the row to a different slot. Any file already
// downloaded keeps its old name, so this is worth telling the user about.
func (u *EpisodeUpdate) Renumbered() bool {
	return u.PrevSeason != u.Episode.Season || u.PrevEpisode != u.Episode.Episode
}

// EpisodeInsert is a new row. Episode carries the merged content, the initial status and
// the conflicted flag.
type EpisodeInsert struct {
	Episode Episode
	Members []ProviderEpisode
	Claims  []ProviderEpisode
}

// PlanEpisodeMerge decides how a reconciled set maps onto the stored episodes of a series, so
// that a refresh never loses local state.
//
// preferred names the provider whose numbering is authoritative, and order lists the
// participating providers in configured order, which decides precedence among the others when
// merging content.
//
// Each incoming episode is matched to stored rows by provider episode id first, because that
// survives renumbering, then by slot. Rows nothing matched are orphaned if they hold local state
// and deleted otherwise. The plan is pure: the caller applies it.
func PlanEpisodeMerge(existing []ExistingEpisode, in ReconciledSet, preferred string, order []string) EpisodePlan {
	var plan EpisodePlan
	groups := planGroups(in, preferred, &plan)

	claimed := make(map[int64]bool, len(existing))
	rows := make([][]*ExistingEpisode, len(groups))
	byRef := map[providerRef][]*ExistingEpisode{}
	bySlot := map[slot]*ExistingEpisode{}
	for i := range existing {
		e := &existing[i]
		for provider, id := range e.Providers {
			byRef[providerRef{provider, id}] = append(byRef[providerRef{provider, id}], e)
		}
		if !e.Orphaned {
			bySlot[slot{e.Season, e.Episode.Episode}] = e
		}
	}

	// Matching by id runs in two passes over all groups, preferred provider first, so that when
	// providers split one episode across two groups the stored row goes with the group whose
	// numbering it's stored under.
	for i, g := range groups {
		for _, e := range byRef[providerRef{preferred, g.pref.ProviderID}] {
			if !claimed[e.ID] {
				claimed[e.ID] = true
				rows[i] = append(rows[i], e)
			}
		}
	}
	for i, g := range groups {
		for _, m := range g.members {
			if m.Provider == preferred {
				continue
			}
			for _, e := range byRef[providerRef{m.Provider, m.ProviderID}] {
				if !claimed[e.ID] {
					claimed[e.ID] = true
					rows[i] = append(rows[i], e)
				}
			}
		}
	}

	// Slot matching catches rows with no usable id: never had one, or the provider deleted the
	// record and recreated it under a new id, which happens. Orphans are deliberately excluded,
	// so an orphan only comes back when its own id does. Otherwise any new episode landing on an
	// old orphan's code would inherit its file and status.
	for i, g := range groups {
		if len(rows[i]) > 0 {
			continue
		}
		if e := bySlot[slot{g.pref.Season, g.pref.Episode}]; e != nil && !claimed[e.ID] {
			claimed[e.ID] = true
			rows[i] = append(rows[i], e)
			log.Debug("episode matched by slot", "code", FormatCode(g.pref.Season, g.pref.Episode),
				"row", e.ID, "provider", preferred, "provider_id", g.pref.ProviderID)
		}
	}

	for i, g := range groups {
		content := MergeEpisode(g.members, preferred, order)
		content.Conflicted = g.conflicted
		if len(rows[i]) == 0 {
			content.Status = g.status
			plan.Insert = append(plan.Insert, EpisodeInsert{Episode: content, Members: g.members, Claims: g.claims})
			log.Trace("episode inserted", "code", content.Code(), "status", content.Status)
			continue
		}

		survivor := rows[i][0]
		if len(rows[i]) > 1 {
			survivor = convergeRows(rows[i], &plan)
			log.Debug("rows converged on one episode", "code", content.Code(), "kept", survivor.ID,
				"rows", len(rows[i]))
		}
		u := EpisodeUpdate{
			ID:          survivor.ID,
			Episode:     content,
			Members:     g.members,
			Claims:      g.claims,
			PrevSeason:  survivor.Season,
			PrevEpisode: survivor.Episode.Episode,
			WasOrphaned: survivor.Orphaned,
		}
		u.Episode.ID = survivor.ID
		plan.Update = append(plan.Update, u)
		switch {
		case u.Renumbered():
			log.Debug("episode renumbered", "row", u.ID, "from", FormatCode(u.PrevSeason, u.PrevEpisode),
				"to", content.Code())
		case u.WasOrphaned:
			log.Debug("orphaned episode listed again", "row", u.ID, "code", content.Code())
		default:
			log.Trace("episode updated", "row", u.ID, "code", content.Code())
		}
	}

	for i := range existing {
		e := &existing[i]
		if !claimed[e.ID] {
			disposeRow(e, &plan)
		}
	}
	slices.Sort(plan.Orphan)
	slices.Sort(plan.Delete)

	log.Debug("episode merge planned", "updates", len(plan.Update), "inserts", len(plan.Insert),
		"orphans", len(plan.Orphan), "deletes", len(plan.Delete), "dropped", plan.Dropped,
		"duplicates", len(plan.Duplicates))
	return plan
}

// MergeEpisode combines providers' descriptions of one episode. The slot comes from the
// preferred provider alone, since numbering is identity and mixing it produces nonsense. Every
// other field takes the first non-empty value, trying the preferred provider first and then
// the rest in order. That's how one provider's synopsis fills in where another has none.
func MergeEpisode(members []ProviderEpisode, preferred string, order []string) Episode {
	ranked := rankByPrecedence(members, func(m ProviderEpisode) string { return m.Provider }, preferred, order)
	var e Episode
	if len(ranked) > 0 && ranked[0].Provider == preferred {
		e.Season, e.Episode = ranked[0].Season, ranked[0].Episode
	}
	for _, m := range ranked {
		e.AbsoluteNumber = cmp.Or(e.AbsoluteNumber, m.AbsoluteNumber)
		e.Name = cmp.Or(e.Name, m.Name)
		e.Overview = cmp.Or(e.Overview, m.Overview)
		e.Airdate = cmp.Or(e.Airdate, m.Airdate)
		if e.AirsAt == nil {
			e.AirsAt = m.AirsAt
		}
	}
	return e
}

// MergeSeriesInfo combines providers' descriptions of a series with the same precedence as
// MergeEpisode: each field from the preferred provider when it has one, otherwise from the
// first provider in order that does.
func MergeSeriesInfo(sources []SeriesSource, preferred string, order []string) SeriesInfo {
	ranked := rankByPrecedence(sources, func(s SeriesSource) string { return s.Provider }, preferred, order)
	var info SeriesInfo
	for _, s := range ranked {
		in := s.Info
		if s.Provider == preferred {
			// The preferred provider's alone. Another's slugs name numberings the series
			// can't be fetched in, and offering them would only fail.
			info.Orderings = in.Orderings
		}
		info.Name = cmp.Or(info.Name, in.Name)
		info.Overview = cmp.Or(info.Overview, in.Overview)
		info.Status = cmp.Or(info.Status, in.Status)
		info.Started = cmp.Or(info.Started, in.Started)
		info.Runtime = cmp.Or(info.Runtime, in.Runtime)
		info.Airtime = cmp.Or(info.Airtime, in.Airtime)
		info.IMDBID = cmp.Or(info.IMDBID, in.IMDBID)
		info.Poster = cmp.Or(info.Poster, in.Poster)
		info.Banner = cmp.Or(info.Banner, in.Banner)
		info.OriginalLanguage = cmp.Or(info.OriginalLanguage, in.OriginalLanguage)
		if len(info.Genres) == 0 {
			info.Genres = in.Genres
		}
		// Every provider's, since each knows names the other doesn't.
		info.AltTitles = append(info.AltTitles, in.AltTitles...)
	}
	info.AltTitles = AltTitles(info.Name, info.AltTitles)
	return info
}

// AltTitles tidies a series' alternative titles: trimmed, without the name itself, and without
// duplicates, ignoring case. The order is kept, so the first provider's come first, and a
// duplicate that knows its language lends it to the first.
func AltTitles(name string, titles []AltTitle) []AltTitle {
	index := map[string]int{strings.ToLower(strings.TrimSpace(name)): -1}
	var out []AltTitle
	for _, t := range titles {
		t.Name = strings.TrimSpace(t.Name)
		k := strings.ToLower(t.Name)
		i, seen := index[k]
		switch {
		case t.Name == "":
		case !seen:
			index[k] = len(out)
			out = append(out, t)
		case i >= 0 && out[i].Language == "":
			out[i].Language = t.Language
		}
	}
	return out
}

type slot struct{ season, episode int }

type providerRef struct{ provider, id string }

// planGroup is an incoming group that has a slot to be stored in.
type planGroup struct {
	pref       ProviderEpisode
	members    []ProviderEpisode
	status     Status
	conflicted bool
	claims     []ProviderEpisode
}

// planGroups keeps the groups that can be stored: those with a preferred-provider member, one
// per slot. The result is in slot order, so the plan comes out the same every time.
func planGroups(in ReconciledSet, preferred string, plan *EpisodePlan) []planGroup {
	bySlot := map[slot][]planGroup{}
	for _, g := range in.Groups {
		if len(g.Members) == 0 {
			continue
		}
		i := slices.IndexFunc(g.Members, func(m ProviderEpisode) bool { return m.Provider == preferred })
		if i < 0 {
			plan.Dropped++
			log.Trace("episode group dropped: no member from the preferred provider", "preferred", preferred,
				"provider", g.Members[0].Provider, "provider_id", g.Members[0].ProviderID)
			continue
		}
		p := g.Members[i]
		s := slot{p.Season, p.Episode}
		bySlot[s] = append(bySlot[s], planGroup{pref: p, members: g.Members, status: g.Status, conflicted: g.Conflicted, claims: g.Claims})
	}

	slots := make([]slot, 0, len(bySlot))
	for s := range bySlot {
		slots = append(slots, s)
	}
	slices.SortFunc(slots, func(a, b slot) int {
		return cmp.Or(cmp.Compare(a.season, b.season), cmp.Compare(a.episode, b.episode))
	})

	groups := make([]planGroup, 0, len(slots))
	for _, s := range slots {
		contenders := bySlot[s]
		if len(contenders) > 1 {
			// The provider itself listed two episodes under one code, and only one can have the
			// slot. The earliest air date wins, then the lowest provider id, so the choice is
			// stable from one refresh to the next.
			slices.SortFunc(contenders, func(a, b planGroup) int {
				return cmp.Or(compareAirdates(a.pref.Airdate, b.pref.Airdate),
					compareProviderIDs(a.pref.ProviderID, b.pref.ProviderID))
			})
			for _, loser := range contenders[1:] {
				plan.Duplicates = append(plan.Duplicates, loser.pref)
				log.Debug("duplicate episode code from the preferred provider", "code", FormatCode(s.season, s.episode),
					"kept", contenders[0].pref.ProviderID, "discarded", loser.pref.ProviderID)
			}
		}
		groups = append(groups, contenders[0])
	}
	return groups
}

// convergeRows picks which of several existing rows keeps an incoming episode, when providers
// that previously disagreed now agree. The others lose the slot: orphaned when they hold local
// state, deleted otherwise. A row with a downloaded file is never discarded.
func convergeRows(rows []*ExistingEpisode, plan *EpisodePlan) *ExistingEpisode {
	survivor := slices.MinFunc(rows, func(a, b *ExistingEpisode) int {
		return cmp.Or(
			-compareBool(a.Filename != "", b.Filename != ""),
			-cmp.Compare(statusRank(a.Status), statusRank(b.Status)),
			-compareBool(a.HasLocalState(), b.HasLocalState()),
			cmp.Compare(a.ID, b.ID),
		)
	})
	for _, e := range rows {
		if e != survivor {
			disposeRow(e, plan)
		}
	}
	return survivor
}

// disposeRow handles a row that no incoming episode will occupy.
func disposeRow(e *ExistingEpisode, plan *EpisodePlan) {
	switch {
	case !e.HasLocalState():
		plan.Delete = append(plan.Delete, e.ID)
		log.Debug("episode deleted: no provider lists it and it has no local state", "row", e.ID, "code", e.Code())
	case !e.Orphaned:
		plan.Orphan = append(plan.Orphan, e.ID)
		log.Debug("episode orphaned: no provider lists it", "row", e.ID, "code", e.Code(), "status", e.Status)
	}
}

// statusRank orders statuses by how much a row with that status is worth keeping when two
// rows compete for one episode. The stored numbers don't serve, since they'd put ignore
// above have.
func statusRank(s Status) int {
	switch s {
	case StatusHave:
		return 4
	case StatusNeedForced:
		return 3
	case StatusNeed:
		return 2
	case StatusIgnore:
		return 1
	default:
		return 0
	}
}

// rankByPrecedence orders items preferred provider first, then by position in order, with
// providers missing from order last. The sort is stable, so ties keep their input order.
func rankByPrecedence[T any](items []T, provider func(T) string, preferred string, order []string) []T {
	rank := func(p string) int {
		if p == preferred {
			return -1
		}
		if i := slices.Index(order, p); i >= 0 {
			return i
		}
		return len(order)
	}
	ranked := slices.Clone(items)
	slices.SortStableFunc(ranked, func(a, b T) int { return cmp.Compare(rank(provider(a)), rank(provider(b))) })
	return ranked
}

// compareAirdates orders YYYY-MM-DD strings, with an unknown date after every known one.
func compareAirdates(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	return cmp.Compare(a, b)
}

// compareProviderIDs orders ids numerically when both are numbers, since that's what both
// current providers use and "999" sorting after "1000" would make the tie-break look arbitrary.
func compareProviderIDs(a, b string) int {
	an, aerr := strconv.ParseInt(a, 10, 64)
	bn, berr := strconv.ParseInt(b, 10, 64)
	if aerr == nil && berr == nil {
		return cmp.Compare(an, bn)
	}
	return cmp.Compare(a, b)
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}
