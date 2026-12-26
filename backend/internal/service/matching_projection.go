package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

func secondsFromMS(ms *int64) *float64 {
	if ms == nil {
		return nil
	}
	return new(float64(*ms) / 1000)
}

func matchingSources(files []IncomingFile, captures []persistence.IncomingGroupingCapture, publication bool) ([]matching.TrialSource, error) {
	sources := make([]matching.TrialSource, 0, len(files))
	for _, file := range files {
		capture, err := matchingCaptureForFile(captures, file.VariantID)
		if err != nil {
			return nil, err
		}
		tags, err := matchingLayoutTags(file.Tags, capture.TagEncoding)
		if err != nil {
			return nil, err
		}
		technical, err := ParseSourceTechnicalAnalysis(capture.ProbeResult)
		if !publication && (err != nil || !matchingAudioReady(capture, technical)) {
			return nil, nil
		}
		if err != nil && !isEmptyProbe(capture.ProbeResult) {
			return nil, fmt.Errorf("parse saved source technical analysis: %w", err)
		}
		fields := catalog.SourceFields(tags)
		source := matching.TrialSource{ID: file.VariantID.String(), File: matching.ExperimentFile{
			Filename: capture.RelativePath, Duration: secondsFromMS(technical.Container.DurationMS),
			Tags: map[string][]string{
				"TITLE": fields["title"], "ARTIST": fields["artist"], "ALBUM": fields["album"],
				"ALBUMARTIST": fields["album_artist"], "DATE": fields["date"],
				"TRACKNUMBER": fields["track_number"], "TRACKTOTAL": fields["track_total"],
				"DISCNUMBER": fields["disc_number"], "DISCTOTAL": fields["disc_total"],
			},
		}}
		for _, location := range file.Locations {
			folder := incomingDirectFolder(location.RootID, location.RelativePath)
			source.Folders = append(source.Folders, folder.root.String()+"\x00"+folder.dir)
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func acousticByRecording(captures []persistence.IncomingGroupingCapture, supplied map[MatchingAcoustIDKey]float64) map[string]map[string]float64 {
	scores := make(map[string]map[string]float64)
	for _, values := range []map[MatchingAcoustIDKey]float64{matchingAcoustIDScores(captures), supplied} {
		for key, score := range values {
			recording, file := strings.ToLower(key.RecordingID), key.FileID.String()
			if scores[recording] == nil {
				scores[recording] = make(map[string]float64)
			}
			if previous, ok := scores[recording][file]; !ok || score > previous {
				scores[recording][file] = score
			}
		}
	}
	return scores
}

func matchingEdition(release domain.Release, row catalogdb.MatchingRelease, acoustic map[string]map[string]float64, artists map[string][]string) (matching.TrialRelease, error) {
	card := matching.TrialRelease{ID: release.Key().Key}
	credits, err := release.ArtistCredits()
	if err != nil {
		return card, err
	}
	tracks, err := release.Tracks()
	if err != nil {
		return card, err
	}
	card.Album = matching.ExperimentAlbum{Title: release.Title(), Credits: credits}
	if len(row.Fields) != 0 {
		var fields struct{ Date string }
		if err := json.Unmarshal(row.Fields, &fields); err != nil {
			return card, err
		}
		card.Album.Year = matching.ReleaseYear([]string{fields.Date})
	}
	if len(tracks) != len(row.Tracks) {
		return card, fmt.Errorf("matching tracklist differs from its snapshot")
	}
	media := make(map[int]bool)
	seen := make(map[[2]int]bool)
	for i, track := range tracks {
		pos, override := track.Position(), track.Overrides()
		saved := row.Tracks[i]
		if saved.Medium != pos.Medium || saved.Position != pos.Ordinal || saved.ID != track.ID() {
			return card, fmt.Errorf("matching position differs from its snapshot")
		}
		key := [2]int{pos.Medium, pos.Ordinal}
		if pos.Medium < 0 || pos.Ordinal < 0 || seen[key] {
			return card, fmt.Errorf("invalid or duplicate matching position")
		}
		seen[key], media[pos.Medium] = true, true
		recording, err := track.Recording()
		if err != nil {
			return card, err
		}
		id := recording.Key().Key
		trackCredits, err := recording.ArtistCredits()
		if err != nil {
			return card, err
		}
		names := artists[id]
		if override.ArtistNames != nil {
			names = *override.ArtistNames
		}
		if saved.ScoringCredits != nil {
			trackCredits = saved.ScoringCredits
		} else if override.ArtistNames != nil || trackCredits == nil && names != nil {
			trackCredits = make([]domain.ArtistCredit, len(names))
			for i, name := range names {
				trackCredits[i] = domain.ArtistCredit{Name: name, JoinPhrase: "; "}
			}
		}
		title := recording.Title()
		if override.Title != nil {
			title = *override.Title
		}
		duration := override.ReleaseLengthMS
		if duration == nil {
			duration = override.DurationMS
		}
		p := matching.TrialPosition{Medium: pos.Medium, Ordinal: pos.Ordinal, RecordingMBID: id,
			Track: matching.ExperimentTrack{Title: title, Credits: trackCredits, Number: pos.Number, Disc: pos.DiscNumber,
				Duration: secondsFromMS(duration), RecordingDuration: secondsFromMS(recording.Metadata().DurationMS)}}
		if saved.Local == nil || saved.Local.MusicBrainz {
			p.AcousticByFile = acoustic[strings.ToLower(id)]
		}
		card.Positions = append(card.Positions, p)
	}
	if row.Complete && len(media) != 0 {
		card.Album.DiscTotal = new(len(media))
	}
	return card, nil
}
