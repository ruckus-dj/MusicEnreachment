package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/catalog"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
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
// evidence. It contains no selected assignment or filesystem-derived data.
type MatchingInput struct {
	FileID            domain.MediaVariantID
	CaptureAnalysisID uuid.UUID
	CaptureIdentity   string
	MetadataWinner    *uuid.UUID
	ProbeWinner       *uuid.UUID
	ProbeResult       []byte

	Fingerprint          *string
	FingerprintWinner    *uuid.UUID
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
	acceptedPublication     bool
	releaseReader           catalogdb.ReleaseReader
	searchKeys              map[domain.MediaVariantID]MatchingSearchKeys
	acoustIDScores          map[MatchingAcoustIDKey]float64
	recordingArtists        map[string][]string
	ignoreCompilationCredit bool
}

// BuildLayoutMatchingInputs scores two-stage layout pairs from frozen inputs.
// A compilation's group credit is not a comparison with a song's performer.
func BuildLayoutMatchingInputs(
	captures []persistence.IncomingGroupingCapture,
	snapshot persistence.ProviderMatchingSnapshot,
	searchKeys map[domain.MediaVariantID]MatchingSearchKeys,
	acoustIDScores map[MatchingAcoustIDKey]float64,
) ([]MatchingInput, error) {
	return buildMatchingInputs(captures, snapshot, matchingScoringOptions{
		searchKeys: searchKeys, acoustIDScores: acoustIDScores,
	})
}

func buildMatchingInputs(
	captures []persistence.IncomingGroupingCapture,
	snapshot persistence.ProviderMatchingSnapshot,
	options matchingScoringOptions,
) ([]MatchingInput, error) {
	candidates, err := (catalog.Candidates{Layouts: snapshot.Releases, SearchScores: snapshot.SearchScores, SearchKeys: options.searchKeys}).Restore(snapshot.Source.ProviderID, options.releaseReader)
	if err != nil {
		return nil, err
	}
	return scoreMatchingGraph(context.Background(), captures, candidates, options)
}

func scoreCatalog(ctx context.Context, captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, acoustID map[MatchingAcoustIDKey]float64) ([]MatchingInput, error) {
	return scoreMatchingGraph(ctx, captures, candidates, matchingScoringOptions{
		acoustIDScores: acoustID,
	})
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

func scoreMatchingGraph(ctx context.Context, captures []persistence.IncomingGroupingCapture, candidates catalog.Candidates, options matchingScoringOptions) ([]MatchingInput, error) {
	if len(candidates.Releases) != len(candidates.Layouts) {
		return nil, catalog.ErrIncomplete
	}
	view, err := incomingFilesFromCaptures(captures)
	if err != nil {
		return nil, err
	}
	sourceFields := catalog.SourceFields
	if options.acceptedPublication {
		sourceFields = catalog.AcceptedSourceFields
	}
	inputs := make([]MatchingInput, 0)
	for _, file := range view.Files {
		capture, err := matchingCaptureForFile(captures, file.VariantID)
		if err != nil {
			return nil, err
		}
		tags, err := matchingLayoutTags(file.Tags, capture.TagEncoding)
		if err != nil {
			return nil, err
		}
		fields := sourceFields(tags)
		trackNumber, trackTotal := matching.PositionAndTotal(fields["track_number"], fields["track_total"])
		discNumber, discTotal := matching.PositionAndTotal(fields["disc_number"], fields["disc_total"])
		technical, err := ParseSourceTechnicalAnalysis(capture.ProbeResult)
		// Retained publication confidence uses the accepted observation even
		// after the live analysis and its fingerprint are gone.
		if !options.acceptedPublication && (err != nil || !matchingAudioReady(capture, technical)) {
			return nil, nil
		}
		if err != nil && !isEmptyProbe(capture.ProbeResult) {
			return nil, fmt.Errorf("parse saved source technical analysis: %w", err)
		}
		var duration *float64
		if technical.Container.DurationMS != nil {
			value := float64(*technical.Container.DurationMS) / 1000
			duration = &value
		}
		releaseMBID, recordingMBID := matchingSourceMBIDs(fields["release_mbid"]), matchingSourceMBIDs(fields["recording_mbid"])
		mbidDiagnostics := matchingMBIDDiagnostics(file.VariantID, fields)
		keys := candidates.SearchKeys[file.VariantID]
		for index, release := range candidates.Releases {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			complete := candidates.Layouts[index].Complete
			credits, err := release.ArtistCredits()
			if err != nil {
				return nil, err
			}
			tracks, err := release.Tracks()
			if err != nil {
				return nil, err
			}
			candidateArtists := make([]string, 0, len(credits))
			for _, credit := range credits {
				if options.acceptedPublication || (textnorm.HasNonWhitespaceRune(credit.Name) && !matching.IsVariousArtistsCredit(credit)) {
					candidateArtists = append(candidateArtists, credit.Name)
				}
			}
			variousArtists := options.acceptedPublication && options.ignoreCompilationCredit && len(candidateArtists) == 1 &&
				strings.EqualFold(strings.TrimSpace(candidateArtists[0]), "Various Artists")
			tracksPerMedium := make(map[int]int)
			mediumCount := make(map[int]struct{})
			for _, candidateTrack := range tracks {
				tracksPerMedium[candidateTrack.Position().Medium]++
				mediumCount[candidateTrack.Position().Medium] = struct{}{}
			}
			releaseScore := matchingSnapshotSearchScore(candidates.SearchScores, keys.Release, release.Key().Key)
			for _, track := range tracks {
				position := track.Position()
				overrides := track.Overrides()
				recording, err := track.Recording()
				if err != nil {
					return nil, err
				}
				recordingKey := recording.Key().Key
				var releaseDuration *float64
				if overrides.ReleaseLengthMS != nil {
					value := float64(*overrides.ReleaseLengthMS) / 1000
					releaseDuration = &value
				}
				// Scoring historically uses one-based storage slots, including pregaps.
				releaseInput := matching.MatchingScoreInput{
					Profile:                        matching.ReleaseMatchingProfile,
					ReleaseArtist:                  matching.MatchingTextPair{Source: fields["album_artist"], Candidate: candidateArtists, Provenance: "saved metadata tags / provider release credits"},
					ReleaseTitle:                   matching.MatchingTextPair{Source: fields["album"], Candidate: []string{release.Title()}, Provenance: "saved metadata tags / provider release title"},
					ReleaseExpectedDurationSeconds: cloneFloat(duration), ReleaseActualDurationSeconds: releaseDuration, ReleaseMusicBrainzScore: releaseScore,
					TrackNumber: trackNumber, DiscNumber: discNumber,
					TrackTotal: trackTotal, DiscTotal: discTotal,
					CandidateTrack: intPointer(position.Ordinal + 1), CandidateDisc: intPointer(position.Medium + 1),
					CandidateTrackTotal: matchingCompleteTotal(complete, tracksPerMedium[position.Medium]), CandidateDiscTotal: matchingCompleteTotal(complete, len(mediumCount)),
					Evidence: matching.MatchingEvidence{ReleaseMBID: releaseMBID},
				}
				if options.acceptedPublication {
					releaseInput = releaseInput.ForAcceptedPublication()
				}
				releaseResult, err := matching.ScoreMatching(releaseInput)
				if err != nil {
					return nil, fmt.Errorf("score release candidate: %w", err)
				}
				trackScore := matchingSnapshotSearchScore(candidates.SearchScores, keys.Recording, recordingKey)
				var acoustID *float64
				if score, ok := options.acoustIDScores[MatchingAcoustIDKey{FileID: file.VariantID, RecordingID: recordingKey}]; ok {
					value := score
					acoustID = &value
				}
				var recordingCreditNames []string
				if overrides.ArtistNames != nil {
					recordingCreditNames = *overrides.ArtistNames
				}
				if recordingCreditNames == nil {
					artists, err := recording.ArtistCredits()
					if err != nil {
						return nil, err
					}
					if artists != nil {
						recordingCreditNames = make([]string, 0, len(artists))
						for _, artist := range artists {
							if !options.acceptedPublication && matching.IsVariousArtistsCredit(artist) {
								continue
							}
							name := artist.DisplayName()
							if name != "" || artist.Artist == nil {
								recordingCreditNames = append(recordingCreditNames, name)
							}
						}
					}
				}
				if recordingCreditNames == nil {
					recordingCreditNames = options.recordingArtists[recordingKey]
				}
				if !options.acceptedPublication {
					recordingCreditNames = textnorm.ArtistValues(recordingCreditNames, nil)
				}
				recordingTitle := recording.Title()
				if overrides.Title != nil {
					recordingTitle = *overrides.Title
				}
				recordingLengthMS := overrides.DurationMS
				if recordingLengthMS == nil {
					recordingLengthMS = recording.Metadata().DurationMS
				}
				var recordingDuration *float64
				if recordingLengthMS != nil {
					value := float64(*recordingLengthMS) / 1000
					recordingDuration = &value
				}
				assignmentInput := matching.MatchingScoreInput{
					Profile:                        matching.RecordingReleaseMatchingProfile,
					ReleaseArtist:                  matching.MatchingTextPair{Source: fields["album_artist"], Candidate: candidateArtists, Provenance: "saved metadata tags / provider release credits"},
					ReleaseTitle:                   matching.MatchingTextPair{Source: fields["album"], Candidate: []string{release.Title()}, Provenance: "saved metadata tags / provider release title"},
					RecordingArtist:                matching.MatchingTextPair{Source: fields["artist"], Candidate: recordingCreditNames, Provenance: "saved metadata tags / provider recording credits"},
					RecordingTitle:                 matching.MatchingTextPair{Source: fields["title"], Candidate: []string{recordingTitle}, Provenance: "saved metadata tags / provider track title"},
					ReleaseExpectedDurationSeconds: cloneFloat(duration), ReleaseActualDurationSeconds: cloneFloat(releaseDuration), ReleaseMusicBrainzScore: releaseScore,
					RecordingExpectedDurationSeconds: cloneFloat(duration), RecordingActualDurationSeconds: recordingDuration,
					RecordingMusicBrainzScore: trackScore, AcoustIDScore: acoustID,
					TrackNumber: trackNumber, DiscNumber: discNumber,
					TrackTotal: trackTotal, DiscTotal: discTotal,
					CandidateTrack: intPointer(position.Ordinal + 1), CandidateDisc: intPointer(position.Medium + 1),
					CandidateTrackTotal: matchingCompleteTotal(complete, tracksPerMedium[position.Medium]), CandidateDiscTotal: matchingCompleteTotal(complete, len(mediumCount)),
					Evidence: matching.MatchingEvidence{ReleaseMBID: releaseMBID, RecordingMBID: recordingMBID, TrackMBID: recordingKey},
				}
				if variousArtists {
					assignmentInput.ReleaseArtist = matching.MatchingTextPair{
						Provenance: "compilation credit is not compared with the source performer",
					}
				}
				if options.acceptedPublication {
					assignmentInput = assignmentInput.ForAcceptedPublication()
				}
				assignmentResult, err := matching.ScoreAssignmentCandidate(assignmentInput)
				if err != nil {
					return nil, fmt.Errorf("score assignment candidate: %w", err)
				}
				inputs = append(inputs, MatchingInput{
					FileID: file.VariantID, CaptureAnalysisID: file.CaptureAnalysisID, CaptureIdentity: file.CaptureIdentity,
					MetadataWinner: cloneUUID(capture.MetadataWinner), ProbeWinner: cloneUUID(capture.ProbeWinner),
					ProbeResult:          append([]byte(nil), capture.ProbeResult...),
					Fingerprint:          cloneString(capture.Fingerprint),
					FingerprintWinner:    cloneUUID(capture.FingerprintWinner),
					Diagnostics:          append([]IncomingGroupingDiagnostic(nil), mbidDiagnostics...),
					SourceReleaseMBIDs:   append([]string(nil), matchingSourceMBIDList(fields["release_mbid"])...),
					SourceRecordingMBIDs: append([]string(nil), matchingSourceMBIDList(fields["recording_mbid"])...),
					ReleaseID:            release.Key().Key, RecordingID: recordingKey,
					Medium: position.Medium, Track: position.Ordinal,
					ReleaseScoreInput: releaseInput, ReleaseScore: releaseResult,
					AssignmentInput: assignmentInput, AssignmentScore: assignmentResult,
				})
			}
		}
	}
	return inputs, nil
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

func cloneFloat(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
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

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func isEmptyProbe(raw []byte) bool { return len(raw) == 0 || string(raw) == "{}" }

func matchingSnapshotSearchScore(scores map[string]map[string]domain.MatchingSearchScore, queryKey, candidateID string) *float64 {
	if queryKey == "" || candidateID == "" {
		return nil
	}
	score, ok := scores[queryKey][candidateID]
	if !ok || !score.Present || math.IsNaN(score.Value) || math.IsInf(score.Value, 0) {
		return nil
	}
	value := score.Value
	return &value
}

// matchingSourceFields maps source metadata aliases without splitting or
// deduplicating observed arrays. Comparison owns stable duplicate handling.
func matchingSourceMBIDs(values []string) string {
	valid, _ := incomingMBIDs(values)
	if len(valid) == 1 {
		return valid[0]
	}
	return ""
}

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
