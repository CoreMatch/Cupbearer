package server

import (
	"log"
	"time"

	"HA-Cupbearer/internal/distribution/model"
)

// scheduleReleaseRetention keeps the two newest selectable releases in each
// project and channel. Older packages follow the same signed grace period as
// an operator deprecation, including the provenance check before removal.
// The caller holds publishMu across scheduling and sweeping.
func (s *Server) scheduleReleaseRetention(now time.Time) error {
	state := s.statesView()
	if state == nil {
		return nil
	}
	records, err := s.store.AllVersions()
	if err != nil {
		return err
	}
	scheduled := make(map[model.VersionRef]model.GraceEntry, len(state.Grace))
	for _, entry := range state.Grace {
		scheduled[model.VersionRef{Project: entry.Project, Channel: entry.Channel, Version: entry.Version}] = entry
	}
	referenced := make(map[model.VersionRef]bool)
	for _, rec := range records {
		if parent := rec.Manifest.Provenance.DerivedFrom; parent != nil {
			referenced[model.VersionRef{Project: rec.Manifest.Project, Channel: parent.Channel, Version: parent.Version}] = true
		}
	}

	type channelKey struct{ project, channel string }
	retained := make(map[channelKey]int)
	keep := make(map[model.VersionRef]bool)

	// AllVersions returns each project's channel in descending publish order.
	for _, rec := range records {
		m := rec.Manifest
		ref := model.VersionRef{Project: m.Project, Channel: m.Channel, Version: m.Version}
		if entry, ok := scheduled[ref]; ok {
			// Repair an interrupted write after the signed state was persisted.
			if !rec.State.Grace || rec.State.RemoveAt != entry.RemoveAt {
				rec.State.Grace, rec.State.GraceAt, rec.State.RemoveAt = true, entry.At, entry.RemoveAt
				if err := s.store.SetVersionState(m.Project, m.Channel, m.Version, rec.State); err != nil {
					return err
				}
			}
			continue
		}
		channel := channelKey{m.Project, m.Channel}
		if retained[channel] < 2 && rec.State.Selectable() {
			retained[channel]++
			keep[ref] = true
		}
	}

	var entries []model.GraceEntry
	at := now.Format(time.RFC3339)
	removeAt := now.Add(defaultRemovalGrace).Format(time.RFC3339)
	for _, rec := range records {
		m := rec.Manifest
		ref := model.VersionRef{Project: m.Project, Channel: m.Channel, Version: m.Version}
		if retained[channelKey{m.Project, m.Channel}] < 2 || keep[ref] || referenced[ref] || rec.State.Grace {
			continue
		}
		entries = append(entries, model.GraceEntry{
			Project: m.Project, Channel: m.Channel, Version: m.Version, At: at, RemoveAt: removeAt,
		})
	}
	if len(entries) == 0 {
		return nil
	}
	if err := s.updateStates(func(next *model.StatesPayload) {
		next.Grace = append(next.Grace, entries...)
	}); err != nil {
		return err
	}
	log.Printf("cupbearer distribution: scheduled %d older versions for removal after grace", len(entries))
	return s.applyRetentionGrace(entries)
}

func (s *Server) applyRetentionGrace(entries []model.GraceEntry) error {
	for _, entry := range entries {
		rec, err := s.store.GetVersion(entry.Project, entry.Channel, entry.Version)
		if err != nil {
			return err
		}
		if rec == nil {
			continue
		}
		rec.State.Grace, rec.State.GraceAt, rec.State.RemoveAt = true, entry.At, entry.RemoveAt
		if err := s.store.SetVersionState(entry.Project, entry.Channel, entry.Version, rec.State); err != nil {
			return err
		}
	}
	return nil
}
