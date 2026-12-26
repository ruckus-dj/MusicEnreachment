package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

type MatchingSearchKeys = catalog.SearchKeys

// MatchingAcoustIDKey scopes a fingerprint result to the exact candidate
// recording that the provider matched.
type MatchingAcoustIDKey struct {
	FileID      domain.MediaVariantID
	RecordingID string
}

// MatchingInput is one file/release/recording edge projected from saved
// evidence. Suggestions are for manual review only.
type MatchingInput struct {
	suggested            bool
	FileID               domain.MediaVariantID
	CaptureAnalysisID    uuid.UUID
	CaptureIdentity      string
	Diagnostics          []IncomingGroupingDiagnostic
	SourceReleaseMBIDs   []string
	SourceRecordingMBIDs []string
	ReleaseID            string
	RecordingID          string
	Medium               int
	Track                int
	ReleaseScoreInput    matching.MatchingScoreInput
	ReleaseScore         matching.MatchingScore
	AssignmentInput      matching.MatchingScoreInput
	AssignmentScore      matching.MatchingScore
}

type matchingScoringOptions struct {
	searchKeys       map[domain.MediaVariantID]MatchingSearchKeys
	acoustIDScores   map[MatchingAcoustIDKey]float64
	recordingArtists map[string][]string
	threshold        float64
	manual           bool
}

// BuildLayoutMatchingInputs scores layout pairs from frozen inputs.
// A compilation's group credit is not a comparison with a song's performer.
func BuildLayoutMatchingInputs(
	captures []persistence.IncomingGroupingCapture,
	snapshot persistence.ProviderMatchingSnapshot,
	searchKeys map[domain.MediaVariantID]MatchingSearchKeys,
	acoustIDScores map[MatchingAcoustIDKey]float64,
) ([]MatchingInput, error) {
	return buildMatchingInputs(context.Background(), captures, snapshot, matchingScoringOptions{
		searchKeys: searchKeys, acoustIDScores: acoustIDScores, threshold: matching.TrialThreshold,
	})
}

func buildMatchingInputs(ctx context.Context,
	captures []persistence.IncomingGroupingCapture,
	snapshot persistence.ProviderMatchingSnapshot,
	options matchingScoringOptions,
) ([]MatchingInput, error) {
	candidates, err := (catalog.Candidates{Layouts: snapshot.Releases, SearchScores: snapshot.SearchScores, SearchKeys: options.searchKeys}).Restore(snapshot.Source.ProviderID, catalogdb.SnapshotReader{ProviderCode: "musicbrainz"})
	if err != nil {
		return nil, err
	}
	return reviewCatalog(ctx, captures, candidates, options)
}

func reviewCatalog(ctx context.Context, captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, options matchingScoringOptions) ([]MatchingInput, error) {
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return nil, err
	}
	_, _, edges, err := scoreMatchingGraph(ctx, view.Files, captures, candidates, options, true)
	return edges, err
}

func matchingAudioReady(capture persistence.IncomingGroupingCapture, technical SourceTechnicalAnalysis) bool {
	return capture.Ready && len(technical.Streams) == 1 && technical.Container.DurationMS != nil &&
		*technical.Container.DurationMS > 0 && capture.HasLocalFingerprint()
}

func matchingGroupAudioReady(captures []persistence.IncomingGroupingCapture) bool {
	for _, capture := range captures {
		technical, err := ParseSourceTechnicalAnalysis(capture.ProbeResult)
		if err != nil || !matchingAudioReady(capture, technical) {
			return false
		}
	}
	return true
}

func scoreMatchingGraph(ctx context.Context, files []IncomingFile, captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, options matchingScoringOptions, review bool) (*matching.TrialResult, bool, []MatchingInput, error) {
	if len(candidates.Releases) != len(candidates.Layouts) {
		return nil, false, nil, catalog.ErrIncomplete
	}
	sources, err := matchingSources(files, captures, false)
	if err != nil || len(sources) == 0 {
		return nil, false, nil, err
	}
	byID := make(map[string]IncomingFile, len(files))
	for _, file := range files {
		byID[file.VariantID.String()] = file
	}
	acoustic := acousticByRecording(captures, options.acoustIDScores)
	var ranking matching.TrialRanking
	var edges []MatchingInput
	for i, release := range candidates.Releases {
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		row := candidates.Layouts[i]
		card, err := matchingEdition(release, row, acoustic, options.recordingArtists)
		if err != nil {
			return nil, false, nil, err
		}
		if card.ID != row.ProviderKey {
			return nil, false, nil, catalog.ErrIncomplete
		}
		start := len(edges)
		var observe matching.ObservePair
		if review {
			counts := make(map[int]int)
			for _, p := range card.Positions {
				counts[p.Medium]++
			}
			observe = func(source matching.TrialSource, p matching.TrialPosition, score matching.ExperimentScore, factors []matching.MatchingFactor) {
				edges = append(edges, reviewPair(byID[source.ID], source, card, p, score, factors, row.Complete, counts[p.Medium]))
			}
		}
		result, err := matching.PreviewTrial(ctx, sources, card, options.threshold, 1_000_000, observe)
		if err != nil {
			return nil, false, nil, err
		}
		for j := start; j < len(edges); j++ {
			position, ok := result.Selected[edges[j].FileID.String()]
			edges[j].suggested = ok && position.Medium == edges[j].Medium && position.Ordinal == edges[j].Track
			edges[j].ReleaseScore = matching.MatchingScore{Profile: matching.ReleaseMatchingProfile, Confidence: result.Score.Value, TotalWeight: result.Score.Weight}
		}
		albumThreshold := options.threshold
		if options.manual {
			albumThreshold = 0
		}
		ranking.Consider(result, albumThreshold)
	}
	return ranking.Best, ranking.Tied, edges, ctx.Err()
}

func reviewPair(file IncomingFile, source matching.TrialSource, card matching.TrialRelease, p matching.TrialPosition, score matching.ExperimentScore, factors []matching.MatchingFactor, complete bool, count int) MatchingInput {
	fields := catalog.SourceFields(file.Tags)
	pair := matching.MatchingScoreInput{
		Profile:                          matching.RecordingReleaseMatchingProfile,
		RecordingTitle:                   matching.MatchingTextPair{Source: source.File.Tags["TITLE"], Candidate: []string{p.Track.Title}},
		ReleaseTitle:                     matching.MatchingTextPair{Source: source.File.Tags["ALBUM"], Candidate: []string{card.Album.Title}},
		RecordingArtist:                  matching.MatchingTextPair{Source: source.File.Tags["ARTIST"]},
		ReleaseArtist:                    matching.MatchingTextPair{Source: source.File.Tags["ALBUMARTIST"]},
		RecordingExpectedDurationSeconds: source.File.Duration, RecordingActualDurationSeconds: p.Track.Duration,
		CandidateTrack: p.Track.Number, CandidateDisc: p.Track.Disc, AcoustIDScore: p.Track.AcoustID,
		CandidateTrackTotal: matchingCompleteTotal(complete, count), CandidateDiscTotal: card.Album.DiscTotal,
	}
	if pair.RecordingActualDurationSeconds == nil {
		pair.RecordingActualDurationSeconds = p.Track.RecordingDuration
	}
	for _, credit := range p.Track.Credits {
		if !matching.IsVariousArtistsCredit(credit) {
			pair.RecordingArtist.Candidate = append(pair.RecordingArtist.Candidate, credit.DisplayName())
		}
	}
	for _, credit := range card.Album.Credits {
		if !matching.IsVariousArtistsCredit(credit) {
			pair.ReleaseArtist.Candidate = append(pair.ReleaseArtist.Candidate, credit.DisplayName())
		}
	}
	pair.TrackNumber, pair.TrackTotal = matching.PositionAndTotal(source.File.Tags["TRACKNUMBER"], source.File.Tags["TRACKTOTAL"])
	pair.DiscNumber, pair.DiscTotal = matching.PositionAndTotal(source.File.Tags["DISCNUMBER"], source.File.Tags["DISCTOTAL"])
	return MatchingInput{
		FileID: file.VariantID, CaptureAnalysisID: file.CaptureAnalysisID, CaptureIdentity: file.CaptureIdentity,
		ReleaseID: card.ID, RecordingID: p.RecordingMBID, Medium: p.Medium, Track: p.Ordinal,
		Diagnostics:        matchingMBIDDiagnostics(file.VariantID, fields),
		SourceReleaseMBIDs: matchingSourceMBIDList(fields["release_mbid"]), SourceRecordingMBIDs: matchingSourceMBIDList(fields["recording_mbid"]),
		AssignmentInput: pair, AssignmentScore: matching.MatchingScore{Profile: pair.Profile, Confidence: score.Value, TotalWeight: score.Weight, Factors: factors},
		ReleaseScoreInput: matching.MatchingScoreInput{Profile: matching.ReleaseMatchingProfile, ReleaseArtist: pair.ReleaseArtist, ReleaseTitle: pair.ReleaseTitle},
	}
}

func matchingCompleteTotal(complete bool, total int) *int {
	if !complete || total < 1 {
		return nil
	}
	return intPointer(total)
}

// matchingLayoutTags uses only the saved overlay. Unlike the display path,
// automatic calculation must not silently drop a mismatched or invalid report.
func matchingLayoutTags(tags map[string][]string, saved json.RawMessage) (map[string][]string, error) {
	effective, _, err := tagencoding.ProjectSaved(tags, saved)
	if err != nil {
		return nil, fmt.Errorf("project matching tags: %w", err)
	}
	return effective, nil
}

func matchingCaptureForFile(captures []persistence.IncomingGroupingCapture, id domain.MediaVariantID) (persistence.IncomingGroupingCapture, error) {
	var selected *persistence.IncomingGroupingCapture
	fingerprintConflict := false
	for _, capture := range captures {
		if !capture.VariantID.Equal(&id) {
			continue
		}
		if selected == nil {
			copy := capture
			selected = &copy
			continue
		}
		if !bytes.Equal(selected.ProbeResult, capture.ProbeResult) ||
			!reflect.DeepEqual(selected.MetadataWinner, capture.MetadataWinner) || !reflect.DeepEqual(selected.ProbeWinner, capture.ProbeWinner) ||
			!reflect.DeepEqual(selected.CaptureAnalysisID, capture.CaptureAnalysisID) {
			return persistence.IncomingGroupingCapture{}, fmt.Errorf("incoming variant has conflicting saved matching evidence")
		}
		if !persistence.SameAcoustIDFingerprintIdentity(*selected, capture) {
			fingerprintConflict = true
		}
	}
	if selected == nil {
		return persistence.IncomingGroupingCapture{}, fmt.Errorf("incoming variant has no saved matching capture")
	}
	if fingerprintConflict {
		selected.Fingerprint = nil
		selected.FingerprintResultID = nil
		selected.FingerprintWinner = nil
		selected.FingerprintDuration = nil
		selected.FingerprintVersion = nil
		selected.FingerprintBanner = nil
		selected.FingerprintAlgorithmNamespace = nil
		selected.FingerprintAlgorithmID = nil
		selected.FingerprintCalculatedAt = nil
		selected.FingerprintParserVersion = nil
	}
	return *selected, nil
}

func cloneUUID(value *uuid.UUID) *uuid.UUID {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func isEmptyProbe(raw []byte) bool { return len(raw) == 0 || string(raw) == "{}" }

func matchingSourceMBIDList(values []string) []string {
	valid, _ := incomingMBIDs(values)
	return valid
}

func matchingMBIDDiagnostics(fileID domain.MediaVariantID, fields map[string][]string) []IncomingGroupingDiagnostic {
	diagnostics := make([]IncomingGroupingDiagnostic, 0, 4)
	for _, field := range []struct {
		name string
		code string
	}{{"release_mbid", "release"}, {"recording_mbid", "recording"}} {
		valid, invalid := incomingMBIDs(fields[field.name])
		if len(invalid) != 0 {
			diagnostics = append(diagnostics, IncomingGroupingDiagnostic{VariantID: domain.MediaMember(fileID), Code: "invalid_" + field.code + "_mbid", Values: append([]string(nil), invalid...)})
		}
		if len(valid) > 1 {
			diagnostics = append(diagnostics, IncomingGroupingDiagnostic{VariantID: domain.MediaMember(fileID), Code: "multiple_" + field.code + "_mbids", Values: append([]string(nil), valid...)})
		}
	}
	return diagnostics
}

func intPointer(value int) *int { return &value }
