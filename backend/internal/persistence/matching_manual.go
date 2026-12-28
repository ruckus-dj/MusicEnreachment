package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
	"github.com/uptrace/bun"
)

// MatchingManualAssignment is an explicit member-to-position choice. Medium
// and Position are one-based, as they are in the persisted review proposal.
type MatchingManualAssignment struct {
	FileMemberID    domain.MediaVariantID `json:"file_member_id"`
	ProviderTrackID uuid.UUID             `json:"provider_track_id"`
	Medium          int                   `json:"medium"`
	Position        int                   `json:"position"`
	TitleOverride   *string               `json:"title_override,omitempty"`
	ArtistOverrides *[]string             `json:"artist_overrides,omitempty"`
}

// MatchingManualMember describes one whole-group member and any assigned
// provider position. Unassigned members remain represented in the response.
type MatchingManualMember struct {
	FileMemberID domain.MediaVariantID     `json:"file_member_id"`
	Locations    []string                  `json:"locations"`
	Assignment   *MatchingManualAssignment `json:"assignment,omitempty"`
}

// MatchingManualReleaseLayout is the selected release layout from the same
// persisted proposal used to validate a manual matching preview.
type MatchingManualReleaseLayout struct {
	ProviderReleaseID uuid.UUID                             `json:"provider_release_id"`
	ReleaseID         string                                `json:"release_id"`
	Title             string                                `json:"title"`
	TracklistComplete bool                                  `json:"tracklist_complete"`
	Positions         []MatchingManualReleaseLayoutPosition `json:"positions"`
}

type MatchingManualReleaseLayoutPosition struct {
	TrackID         uuid.UUID `json:"track_id"`
	Medium          int       `json:"medium"`
	Position        int       `json:"position"`
	DisplayedNumber string    `json:"displayed_number"`
	RecordingID     string    `json:"recording_id"`
	Title           string    `json:"title"`
}

// MatchingManualPreview is also the immutable response stored by confirmation.
type MatchingManualPreview struct {
	GroupID            uuid.UUID                   `json:"group_id"`
	EvaluationRevision string                      `json:"evaluation_revision"`
	ProviderReleaseID  uuid.UUID                   `json:"provider_release_id"`
	SelectedRelease    MatchingManualReleaseLayout `json:"selected_release"`
	LocalReleaseID     uuid.UUID                   `json:"local_release_id,omitempty"`
	PreviewDigest      string                      `json:"preview_digest"`
	Members            []MatchingManualMember      `json:"members"`
	OmittedMemberIDs   []domain.MediaVariantID     `json:"omitted_member_ids"`
	// ConfirmedSources is set only on a confirmation response, where it records
	// the exact associations materialized by that transaction. Previews and
	// receipt replays keep it absent or identical to the stored response.
	ConfirmedSources []MatchingConfirmedSource `json:"confirmed_sources,omitempty"`
}

type manualProposal struct {
	Version         int                     `json:"version"`
	GroupID         uuid.UUID               `json:"group_id"`
	SelectedRelease *manualProposalRelease  `json:"selected_release"`
	Releases        []manualProposalRelease `json:"releases"`
	Files           []manualProposalFile    `json:"files"`
}
type manualProposalFile struct {
	FileMemberID domain.MediaVariantID `json:"file_member_id"`
	RawTags      json.RawMessage       `json:"raw_tags"`
	Diagnostics  json.RawMessage       `json:"diagnostics"`
}
type manualProposalRelease struct {
	ProviderReleaseID uuid.UUID                `json:"provider_release_id"`
	ReleaseID         string                   `json:"release_id"`
	Title             string                   `json:"title"`
	TracklistComplete bool                     `json:"tracklist_complete"`
	Positions         []manualProposalPosition `json:"positions"`
}
type manualProposalPosition struct {
	TrackID         uuid.UUID `json:"track_id"`
	Medium          int       `json:"medium"`
	Position        int       `json:"position"`
	RecordingID     string    `json:"recording_id"`
	DisplayedNumber string    `json:"displayed_number"`
	Title           string    `json:"title"`
}

type manualCurrentState struct {
	LocalReleaseID *uuid.UUID          `json:"local_release_id,omitempty"`
	ReleaseMethod  string              `json:"release_method,omitempty"`
	Tracks         []manualTrackState  `json:"tracks"`
	Sources        []manualSourceState `json:"sources"`
}
type manualTrackState struct {
	ProviderTrackID  uuid.UUID       `json:"provider_track_id"`
	LocalTrackID     *uuid.UUID      `json:"local_track_id,omitempty"`
	Method           string          `json:"method,omitempty"`
	LocalRecordingID *uuid.UUID      `json:"local_recording_id,omitempty"`
	Title            *string         `json:"title,omitempty"`
	Artists          []string        `json:"artists"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
}
type manualSourceState struct {
	MemberID       domain.MediaVariantID `json:"member_id"`
	TrackID        uuid.UUID             `json:"track_id"`
	DecisionMethod string                `json:"decision_method"`
	Selected       bool                  `json:"selected"`
	Compatible     bool                  `json:"compatible"`
	DecisionOrigin *string               `json:"decision_origin,omitempty"`
}

// PreviewMatchingManual reads the full persisted evaluation scope and current
// target state without writing any rows.
func (repository *IncomingMatchCandidateRepository) PreviewMatchingManual(ctx context.Context, groupID uuid.UUID, expectedEvaluationRevision string, providerReleaseID uuid.UUID, explicitAssignments []MatchingManualAssignment) (MatchingManualPreview, error) {
	var result MatchingManualPreview
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("preview manual matching: lock output admission gate: %w", err)
		}
		if err := lockMatchingGroupSourceEvidence(ctx, tx, groupID); err != nil {
			return fmt.Errorf("preview manual matching: lock source mutations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("preview manual matching: lock provider configuration: %w", err)
		}
		var err error
		result, _, err = repository.previewMatchingManualTx(ctx, tx, groupID, expectedEvaluationRevision, providerReleaseID, explicitAssignments)
		return err
	})
	return result, err
}

// ConfirmMatchingManual persists one immutable receipt and materializes only
// explicitly assigned members in one transaction.
func (repository *IncomingMatchCandidateRepository) ConfirmMatchingManual(ctx context.Context, groupID uuid.UUID, expectedEvaluationRevision string, providerReleaseID uuid.UUID, explicitAssignments []MatchingManualAssignment, previewDigest string, requestID uuid.UUID) (MatchingManualPreview, error) {
	if requestID == uuid.Nil || previewDigest == "" {
		return MatchingManualPreview{}, errors.New("manual matching confirmation identity is invalid")
	}
	var result MatchingManualPreview
	err := repository.db.RunInTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(ctx context.Context, tx bun.Tx) error {
		if err := AcquireOutputAdmissionGate(ctx, tx); err != nil {
			return fmt.Errorf("confirm manual matching: lock output admission gate: %w", err)
		}
		if err := lockMatchingGroupSources(ctx, tx, []uuid.UUID{groupID}, true, false); err != nil {
			return fmt.Errorf("confirm manual matching: lock source mutations: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtext(?))`, "musicbrainz-config"); err != nil {
			return fmt.Errorf("confirm manual matching: lock provider configuration: %w", err)
		}
		intent, err := json.Marshal(struct {
			GroupID       uuid.UUID                  `json:"group_id"`
			Revision      string                     `json:"evaluation_revision"`
			Release       uuid.UUID                  `json:"provider_release_id"`
			Assignments   []MatchingManualAssignment `json:"assignments"`
			PreviewDigest string                     `json:"preview_digest"`
		}{groupID, expectedEvaluationRevision, providerReleaseID, canonicalManualAssignments(explicitAssignments), previewDigest})
		if err != nil {
			return err
		}
		hash := sha256.Sum256(intent)
		intentHash := hex.EncodeToString(hash[:])
		var saved struct {
			IntentHash string `bun:"intent_hash"`
			Response   []byte `bun:"response"`
		}
		err = tx.NewRaw(`SELECT intent_hash, response FROM manual_matching_receipt WHERE request_id=?`, requestID).Scan(ctx, &saved)
		if err == nil {
			if saved.IntentHash != intentHash {
				return ErrIncomingMatchConflict
			}
			return json.Unmarshal(saved.Response, &result)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("confirm manual matching: read receipt: %w", err)
		}
		var state manualMatchingTxState
		result, state, err = repository.previewMatchingManualTx(ctx, tx, groupID, expectedEvaluationRevision, providerReleaseID, explicitAssignments)
		if err != nil {
			return err
		}
		if result.PreviewDigest != previewDigest {
			return ErrIncomingMatchConflict
		}
		if state.currentArtist == nil {
			if err := requireMusicBrainzCanonicalWitness(ctx, tx, state.fence.ProviderID, state.header.CanonicalDependencies); err != nil {
				return err
			}
		}
		var touchedTrackIDs []uuid.UUID
		state.touchedTrackIDs = &touchedTrackIDs
		var confirmedLinks []manualConfirmedLink
		bindings := make(matchingBindingChanges)
		if err := materializeManualMatching(ctx, tx, state, result, explicitAssignments, &confirmedLinks, bindings); err != nil {
			return err
		}
		if _, err := promoteIncomingGroupMatchingManual(ctx, tx, groupID); err != nil {
			return err
		}
		var localReleaseID uuid.UUID
		providerID := state.fence.ProviderID
		if state.currentArtist != nil {
			providerID = state.currentArtist.source.ProviderID
		}
		if err := tx.NewRaw(`SELECT local_release_id FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, providerID, providerReleaseID).Scan(ctx, &localReleaseID); err != nil {
			return fmt.Errorf("confirm manual matching: read local release mapping: %w", err)
		}
		result.LocalReleaseID = localReleaseID
		if err := enqueueLibraryReleaseArtworkTx(ctx, tx, repository.riverInserter, localReleaseID); err != nil {
			return err
		}
		result.ConfirmedSources, err = resolveManualConfirmedSources(ctx, tx, localReleaseID, confirmedLinks)
		if err != nil {
			return fmt.Errorf("confirm manual matching: capture confirmed sources: %w", err)
		}
		positions, err := manualMatchingPublicationPositions(ctx, tx, localReleaseID, touchedTrackIDs)
		if err != nil {
			return err
		}
		var outputEpoch uuid.UUID
		if err := tx.NewRaw(`SELECT output_epoch FROM publication_namespace_state WHERE singleton=true`).Scan(ctx, &outputEpoch); err != nil {
			return fmt.Errorf("confirm manual matching: read output epoch: %w", err)
		}
		// Empty accepted confirmations may materialize a release without positions.
		// Preserve that matching behavior without manufacturing publication work.
		if len(positions) > 0 {
			if err := NewSetupManagerRepository(repository.db).RequestPublicationReconciliationWith(ctx, tx, outputEpoch, positions, []string{"manual_confirmation"}); err != nil {
				return fmt.Errorf("confirm manual matching: request publication reconciliation: %w", err)
			}
		}
		if err := bindings.request(ctx, tx, positions); err != nil {
			return err
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("confirm manual matching: encode receipt response: %w", err)
		}
		if _, err := tx.NewRaw(`INSERT INTO manual_matching_receipt
			(request_id,group_id,local_release_id,original_local_release_id,intent_hash,preview_digest,response)
			VALUES (?,?,?,?,?,?,?::jsonb)`, requestID, groupID, result.LocalReleaseID, result.LocalReleaseID,
			intentHash, previewDigest, string(encoded)).Exec(ctx); err != nil {
			return fmt.Errorf("confirm manual matching: write receipt: %w", err)
		}
		return repository.requestManualAutoAlbumPublication(ctx, tx, publicationManualConfirmation{
			Kind: MatchingReceiptKindManual, RequestID: requestID, ReleaseID: result.LocalReleaseID,
			ProviderID: providerID, ProviderReleaseID: providerReleaseID, Epoch: outputEpoch, Sources: result.ConfirmedSources,
		})
	})
	return result, matchingWriteConflict(err)
}

type manualMatchingTxState struct {
	currentMembers  map[domain.MediaVariantID]IncomingMatchMemberFence
	header          IncomingMatchEvaluationHeader
	fence           IncomingMatchProviderFence
	release         catalogdb.MatchingRelease
	localReleaseID  *uuid.UUID
	currentArtist   *manualCurrentArtistPlan
	touchedTrackIDs *[]uuid.UUID
}

func (repository *IncomingMatchCandidateRepository) previewMatchingManualTx(ctx context.Context, tx bun.Tx, groupID uuid.UUID, expectedRevision string, releaseID uuid.UUID, assignments []MatchingManualAssignment) (MatchingManualPreview, manualMatchingTxState, error) {
	var result MatchingManualPreview
	var state manualMatchingTxState
	if groupID == uuid.Nil || expectedRevision == "" || releaseID == uuid.Nil {
		return result, state, errors.New("manual matching identity is invalid")
	}
	if err := validateManualAssignments(assignments); err != nil {
		return result, state, err
	}
	var err error
	state.header, err = readIncomingMatchEvaluationHeader(ctx, tx, groupID)
	if errors.Is(err, sql.ErrNoRows) {
		return result, state, ErrIncomingMatchConflict
	}
	if err != nil {
		return result, state, fmt.Errorf("manual matching: read evaluation: %w", err)
	}
	if state.header.EvaluationRevision != expectedRevision {
		return result, state, ErrIncomingMatchConflict
	}
	if state.header.ResultKind == MatchingArtistCurrentResultKind || state.header.ResultKind == MatchingFallbackCurrentResultKind {
		return previewManualCurrentArtistTx(ctx, tx, state, releaseID, assignments)
	}
	if err := json.Unmarshal(state.header.ProviderFences, &state.fence); err != nil {
		return result, state, fmt.Errorf("manual matching: decode provider fences: %w", err)
	}
	if state.fence.ProviderID != state.header.ProviderID || state.fence.ProviderSourceID != state.header.ProviderSourceID || state.fence.ConfigurationIdentity != state.header.ProviderConfigurationIdentity || state.fence.Namespace != state.header.ProviderNamespace || state.fence.Endpoint != state.header.ProviderEndpoint || state.fence.CacheKey != state.header.CacheKey || !equalOptionalString(state.fence.CacheRevision, state.header.CacheRevision) || state.fence.AcceptedProjectionRevision != state.header.ProviderSnapshotRevision {
		return result, state, ErrIncomingMatchConflict
	}
	group := IncomingMatchGroupEvaluation{GroupID: groupID, GroupRevision: state.header.GroupRevision, Evidence: state.header.EvaluationEvidence, CanonicalDependencies: state.header.CanonicalDependencies}
	if err := tx.NewRaw(`SELECT file_member_id,work_id FROM incoming_match_evaluation_member WHERE group_id=? ORDER BY file_member_id`, groupID).Scan(ctx, &group.Members); err != nil {
		return result, state, err
	}
	if len(group.Members) == 0 {
		return result, state, ErrIncomingMatchConflict
	}
	// Resolve execution again under the source locks on both preview and
	// confirmation. Keep the saved evaluation immutable. The usual prelude
	// validates the resolved work, active membership and provider fences.
	ids := make([]domain.MediaVariantID, len(group.Members))
	for i, member := range group.Members {
		ids[i] = member.FileMemberID
	}
	currentMembers, err := currentManualMatchingMembers(ctx, tx, groupID, ids)
	if err != nil {
		return result, state, err
	}
	if !sameManualMemberFences(group.Members, currentMembers) {
		return result, state, ErrIncomingMatchConflict
	}
	group.Members = currentMembers
	state.currentMembers = make(map[domain.MediaVariantID]IncomingMatchMemberFence, len(currentMembers))
	for _, member := range currentMembers {
		state.currentMembers[member.FileMemberID] = member
	}
	evaluation := IncomingMatchEvaluation{ExpectedGroupsRevision: state.header.GroupsRevision, ExpectedGroupingEpoch: state.header.GroupingEpoch, Provider: state.fence, Groups: []IncomingMatchGroupEvaluation{group}}
	if state.header.FenceVersion == 2 {
		if state.header.TargetRunID == uuid.Nil || len(state.header.TargetCapture) == 0 || len(state.header.TargetCaptureDigest) != sha256.Size {
			return result, state, ErrIncomingMatchConflict
		}
		evaluation.TargetFenceVersion = 2
		evaluation.TargetRunID = state.header.TargetRunID
		evaluation.TargetCapture = append(json.RawMessage(nil), state.header.TargetCapture...)
		evaluation.TargetCaptureDigest = hex.EncodeToString(state.header.TargetCaptureDigest)
	} else if state.header.FenceVersion != 1 || state.header.TargetRunID != uuid.Nil || len(state.header.TargetCapture) != 0 || len(state.header.TargetCaptureDigest) != 0 {
		return result, state, ErrIncomingMatchConflict
	}
	manualContext := manualReviewFenceContext{
		GroupID: groupID, EvaluationRevision: expectedRevision,
		CapturedAuthorityRevision: state.header.MatchingAuthorityRevision,
	}
	if err := lockAndValidateMatchingPrelude(ctx, tx, evaluation, "manual matching", manualContext); err != nil {
		return result, state, err
	}
	authority, err := lockIncomingGroupMatchingAuthority(ctx, tx, groupID)
	if err != nil {
		return result, state, err
	}
	currentAuthority := authority.Revision == state.header.MatchingAuthorityRevision
	manualContinuation := authority.Mode == "manual" && authority.Revision == state.header.MatchingAuthorityRevision+1
	if (state.header.MatchingAuthorityMode != "automatic" && state.header.MatchingAuthorityMode != "manual_review") || (!currentAuthority && !manualContinuation) {
		return result, state, ErrIncomingMatchConflict
	}
	if err := lockAndValidateMatchProvider(ctx, tx, evaluation); err != nil {
		if errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
			return result, state, fmt.Errorf("manual matching: canonical evidence changed: %w", ErrIncomingMatchConflict)
		}
		return result, state, err
	}
	if err := lockManualCanonicalHeader(ctx, tx, groupID, expectedRevision, &state.header); err != nil {
		return result, state, err
	}
	selectedKey := manualProviderReleaseKey(ctx, tx, state.fence.ProviderID, releaseID)
	keyIndex := sort.SearchStrings(state.fence.ReleaseKeys, selectedKey)
	selected := selectedKey != "" && keyIndex < len(state.fence.ReleaseKeys) && state.fence.ReleaseKeys[keyIndex] == selectedKey
	if !selected {
		return result, state, errors.New("manual matching release is not in the persisted evaluation scope")
	}
	var envelope struct {
		Proposal json.RawMessage `json:"review_proposal"`
	}
	if err := json.Unmarshal(state.header.EvaluationEvidence, &envelope); err != nil {
		return result, state, errors.New("manual matching review proposal is invalid")
	}
	var proposal manualProposal
	if err := strictManualDecode(envelope.Proposal, &proposal); err != nil {
		return result, state, errors.New("manual matching review proposal is invalid")
	}
	if proposal.Version != 1 || proposal.GroupID != groupID {
		return result, state, errors.New("manual matching review proposal is invalid")
	}
	var selectedProposal *manualProposalRelease
	for i := range proposal.Releases {
		if proposal.Releases[i].ProviderReleaseID == releaseID {
			selectedProposal = &proposal.Releases[i]
			break
		}
	}
	if selectedProposal == nil || !selectedProposal.TracklistComplete {
		return result, state, errors.New("manual matching selected release layout is unavailable")
	}
	positions := make(map[uuid.UUID]manualProposalPosition, len(selectedProposal.Positions))
	coordinates := make(map[string]uuid.UUID, len(selectedProposal.Positions))
	for _, p := range selectedProposal.Positions {
		if p.TrackID == uuid.Nil || p.Medium < 0 || p.Position < 0 || p.RecordingID == "" {
			return result, state, errors.New("manual matching selected release layout is invalid")
		}
		coord := fmt.Sprintf("%d/%d", p.Medium, p.Position)
		if _, ok := coordinates[coord]; ok {
			return result, state, errors.New("manual matching selected release layout is invalid")
		}
		coordinates[coord] = p.TrackID
		positions[p.TrackID] = p
	}
	for _, a := range assignments {
		p, ok := positions[a.ProviderTrackID]
		if !ok || p.Medium+1 != a.Medium || p.Position+1 != a.Position {
			return result, state, errors.New("manual matching assignment is outside selected release layout")
		}
	}
	var release catalogdb.MatchingRelease
	releases := []catalogdb.MatchingRelease{}
	if err := readMatchingReleases(ctx, tx, state.fence.ProviderSourceID, state.fence.ProviderID, []string{selectedProposal.ReleaseID}, &releases); err != nil {
		return result, state, fmt.Errorf("manual matching: read selected release: %w", err)
	}
	if len(releases) != 1 || releases[0].ID != releaseID || releases[0].ProviderKey != selectedKey || !releases[0].Complete {
		return result, state, ErrIncomingMatchConflict
	}
	release = releases[0]
	state.release = release
	var localID uuid.UUID
	err = tx.NewRaw(`SELECT local_release_id FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, state.fence.ProviderID, releaseID).Scan(ctx, &localID)
	if err == nil {
		state.localReleaseID = &localID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return result, state, err
	}
	captures, err := loadIncomingGroupingCaptures(ctx, tx)
	if err != nil {
		return result, state, err
	}
	memberSet := make(map[domain.MediaVariantID]bool, len(group.Members))
	for _, m := range group.Members {
		memberSet[m.FileMemberID] = true
	}
	locations := make(map[domain.MediaVariantID][]string)
	for _, c := range captures {
		if c.VariantID != nil && memberSet[*c.VariantID] {
			locations[*c.VariantID] = append(locations[*c.VariantID], c.ConfiguredPath+"/"+c.RelativePath)
		}
	}
	assignmentByMember := make(map[domain.MediaVariantID]MatchingManualAssignment, len(assignments))
	for _, a := range assignments {
		if !memberSet[a.FileMemberID] {
			return result, state, errors.New("manual matching assignment references a non-member")
		}
		assignmentByMember[a.FileMemberID] = a
	}
	result = MatchingManualPreview{GroupID: groupID, EvaluationRevision: expectedRevision, ProviderReleaseID: releaseID, Members: make([]MatchingManualMember, 0, len(group.Members)), OmittedMemberIDs: make([]domain.MediaVariantID, 0)}
	result.SelectedRelease = MatchingManualReleaseLayout{
		ProviderReleaseID: selectedProposal.ProviderReleaseID,
		ReleaseID:         selectedProposal.ReleaseID,
		Title:             release.Name,
		TracklistComplete: selectedProposal.TracklistComplete,
		Positions:         make([]MatchingManualReleaseLayoutPosition, 0, len(selectedProposal.Positions)),
	}
	for _, position := range selectedProposal.Positions {
		result.SelectedRelease.Positions = append(result.SelectedRelease.Positions, MatchingManualReleaseLayoutPosition{
			TrackID: position.TrackID, Medium: position.Medium, Position: position.Position,
			DisplayedNumber: position.DisplayedNumber, RecordingID: position.RecordingID, Title: position.Title,
		})
	}
	for _, m := range group.Members {
		paths := locations[m.FileMemberID]
		if len(paths) == 0 {
			return result, state, ErrIncomingMatchConflict
		}
		sort.Strings(paths)
		member := MatchingManualMember{FileMemberID: m.FileMemberID, Locations: paths}
		if a, ok := assignmentByMember[m.FileMemberID]; ok {
			member.Assignment = &a
		} else {
			result.OmittedMemberIDs = append(result.OmittedMemberIDs, m.FileMemberID)
		}
		result.Members = append(result.Members, member)
	}
	current, err := readManualCurrentState(ctx, tx, state.fence.ProviderID, releaseID, selectedProposal.Positions, group.Members)
	if err != nil {
		return result, state, err
	}
	digestInput, err := json.Marshal(struct {
		Header    IncomingMatchEvaluationHeader  `json:"header"`
		Release   catalogdb.MatchingRelease      `json:"release"`
		Members   []MatchingManualMember         `json:"members"`
		Current   manualCurrentState             `json:"current"`
		Authority IncomingGroupMatchingAuthority `json:"authority"`
	}{state.header, release, result.Members, current, authority})
	if err != nil {
		return result, state, err
	}
	sum := sha256.Sum256(digestInput)
	result.PreviewDigest = hex.EncodeToString(sum[:])
	result.LocalReleaseID = state.localReleaseIDOrNil()
	return result, state, nil
}

// Previews also lock the evaluation, so the returned digest and confirmation
// are both based on a current canonical witness.
func lockManualCanonicalHeader(ctx context.Context, tx bun.Tx, groupID uuid.UUID, expectedRevision string, header *IncomingMatchEvaluationHeader) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "incoming-match-evaluation:"+groupID.String()); err != nil {
		return err
	}
	var locked IncomingMatchEvaluationHeader
	err := tx.NewRaw(`SELECT evaluation_revision,provider_source_id,provider_configuration_identity,canonical_dependencies,canonical_review_stale FROM incoming_match_evaluation WHERE group_id=? FOR UPDATE`, groupID).Scan(ctx, &locked)
	if errors.Is(err, sql.ErrNoRows) || err == nil && locked.EvaluationRevision != expectedRevision {
		return ErrIncomingMatchConflict
	}
	if err != nil {
		return fmt.Errorf("manual matching: read locked evaluation: %w", err)
	}
	if !reflect.DeepEqual(header.CanonicalDependencies, locked.CanonicalDependencies) {
		return ErrIncomingMatchConflict
	}
	header.CanonicalDependencies, header.CanonicalReviewStale = locked.CanonicalDependencies, locked.CanonicalReviewStale
	return validateMatchingApplyCanonicalTx(ctx, tx, locked)
}

func (s manualMatchingTxState) localReleaseIDOrNil() uuid.UUID {
	if s.localReleaseID == nil {
		return uuid.Nil
	}
	return *s.localReleaseID
}

func canonicalManualAssignments(in []MatchingManualAssignment) []MatchingManualAssignment {
	out := append([]MatchingManualAssignment(nil), in...)
	for i := range out {
		out[i].TitleOverride = cloneManualString(out[i].TitleOverride)
		out[i].ArtistOverrides = cloneManualStrings(out[i].ArtistOverrides)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FileMemberID.String() < out[j].FileMemberID.String() })
	return out
}
func validateManualAssignments(in []MatchingManualAssignment) error {
	seen := map[domain.MediaVariantID]bool{}
	titles := map[uuid.UUID]*string{}
	artists := map[uuid.UUID]*[]string{}
	for _, a := range in {
		if a.ProviderTrackID == uuid.Nil || a.Medium < 1 || a.Position < 1 || seen[a.FileMemberID] {
			return errors.New("manual matching assignments are invalid")
		}
		seen[a.FileMemberID] = true
		if a.TitleOverride != nil {
			if previous, ok := titles[a.ProviderTrackID]; ok && *previous != *a.TitleOverride {
				return errors.New("manual matching assignments are invalid")
			}
			titles[a.ProviderTrackID] = a.TitleOverride
		}
		if a.ArtistOverrides != nil {
			if previous, ok := artists[a.ProviderTrackID]; ok && !equalManualStrings(*previous, *a.ArtistOverrides) {
				return errors.New("manual matching assignments are invalid")
			}
			artists[a.ProviderTrackID] = a.ArtistOverrides
		}
	}
	return nil
}

func cloneManualString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneManualStrings(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	cloned := make([]string, len(*value))
	copy(cloned, *value)
	return &cloned
}

func equalManualStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
func strictManualDecode(raw json.RawMessage, target any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}
func manualProviderReleaseKey(ctx context.Context, tx bun.Tx, providerID, releaseID uuid.UUID) string {
	var key string
	_ = tx.NewRaw(`SELECT provider_key FROM provider_release WHERE provider_id=? AND id=?`, providerID, releaseID).Scan(ctx, &key)
	return key
}

func readManualCurrentState(ctx context.Context, tx bun.Tx, providerID, releaseID uuid.UUID, positions []manualProposalPosition, members []IncomingMatchMemberFence) (manualCurrentState, error) {
	state := manualCurrentState{Tracks: make([]manualTrackState, 0, len(positions)), Sources: make([]manualSourceState, 0)}
	var id uuid.UUID
	var method string
	err := tx.NewRaw(`SELECT local_release_id,method FROM provider_local_release WHERE provider_id=? AND provider_release_id=?`, providerID, releaseID).Scan(ctx, &id, &method)
	if err == nil {
		state.LocalReleaseID = &id
		state.ReleaseMethod = method
	} else if !errors.Is(err, sql.ErrNoRows) {
		return state, err
	}
	orderedPositions := append([]manualProposalPosition(nil), positions...)
	sort.Slice(orderedPositions, func(i, j int) bool {
		return orderedPositions[i].TrackID.String() < orderedPositions[j].TrackID.String()
	})
	for _, p := range orderedPositions {
		row := manualTrackState{ProviderTrackID: p.TrackID, Artists: []string{}}
		var localID, recordingID uuid.UUID
		var trackMethod string
		var title string
		err := tx.NewRaw(`SELECT m.local_track_id,m.method,t.recording_id,l.title,l.metadata FROM provider_local_track m JOIN release_track t ON t.track_id=m.local_track_id JOIN local_track l ON l.id=t.track_id JOIN provider_local_release r ON r.local_release_id=t.release_id WHERE m.provider_id=? AND m.provider_track_id=? AND r.provider_release_id=? FOR UPDATE OF l`, providerID, p.TrackID, releaseID).Scan(ctx, &localID, &trackMethod, &recordingID, &title, &row.Metadata)
		if err == nil {
			row.LocalTrackID = &localID
			row.Method = trackMethod
			row.LocalRecordingID = &recordingID
			row.Title = &title
			if err := tx.NewRaw(`SELECT name FROM track_artist WHERE track_id=? ORDER BY position FOR UPDATE`, localID).Scan(ctx, &row.Artists); err != nil {
				return state, err
			}
			if row.Artists == nil {
				row.Artists = []string{}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return state, err
		}
		state.Tracks = append(state.Tracks, row)
	}
	for _, m := range members {
		var rows []manualSourceState
		if err := tx.NewRaw(`SELECT media_variant_id AS member_id,track_id,decision_method,selected,compatible,decision_origin FROM track_source WHERE media_variant_id IN (SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=?) ORDER BY track_id`, m.WorkID).Scan(ctx, &rows); err != nil {
			return state, err
		}
		state.Sources = append(state.Sources, rows...)
	}
	return state, nil
}

// manualConfirmedLink identifies one association whose exact IDs are resolved
// after it is attached in the confirmation transaction.
type manualConfirmedLink struct {
	FileMemberID   domain.MediaVariantID
	LocalTrackID   uuid.UUID
	MediaVariantID domain.MediaVariantID
}

// resolveManualConfirmedSources reads every attached association back by its
// exact release position and media variant. The result is sorted so a receipt
// response is deterministic regardless of assignment input order.
func resolveManualConfirmedSources(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, links []manualConfirmedLink) ([]MatchingConfirmedSource, error) {
	if len(links) == 0 {
		return nil, nil
	}
	result := make([]MatchingConfirmedSource, 0, len(links))
	for _, link := range links {
		source, err := readMatchingConfirmedSource(ctx, tx, link.FileMemberID, releaseID, link.LocalTrackID, link.MediaVariantID)
		if err != nil {
			return nil, err
		}
		result = append(result, source)
	}
	sort.Slice(result, func(i, j int) bool {
		left, right := result[i], result[j]
		if left.FileMemberID != right.FileMemberID {
			return left.FileMemberID.String() < right.FileMemberID.String()
		}
		if left.MediaVariantID != right.MediaVariantID {
			return left.MediaVariantID.String() < right.MediaVariantID.String()
		}
		return left.PositionID.String() < right.PositionID.String()
	})
	return result, nil
}

func materializeManualMatching(ctx context.Context, tx bun.Tx, state manualMatchingTxState, preview MatchingManualPreview, assignments []MatchingManualAssignment, confirmed *[]manualConfirmedLink, bindings matchingBindingChanges) error {
	authority := materializationAuthority{method: "manual", bindings: bindings}
	if state.currentArtist != nil {
		return materializeManualCurrentArtist(ctx, tx, *state.currentArtist, preview, state.touchedTrackIDs, confirmed, authority)
	}
	localReleaseID, created, err := ensureLocalRelease(ctx, tx, state.fence.ProviderID, preview.ProviderReleaseID, state.release.Name, authority)
	if err != nil {
		return err
	}
	if !created {
		if err := lockMatchingAlbumRowsNowait(ctx, tx, []uuid.UUID{localReleaseID}); err != nil {
			return matchingDestinationError(err)
		}
	}
	if created {
		evidence, _ := json.Marshal(state.release.FieldEvidence)
		if err := writeManualMetadata(ctx, tx, "local_release", localReleaseID, "title", state.release.ProviderKey, state.fence.ProviderSourceID, state.fence.ProviderID, state.fence.AcceptedProjectionRevision, evidence); err != nil {
			return err
		}
		credits, err := acceptedReleaseArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, preview.ProviderReleaseID)
		if err != nil {
			return err
		}
		if err := materializeMatchingArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, localReleaseID, "release_artist", credits, "", state.fence.AcceptedProjectionRevision, true, bindings); err != nil {
			return err
		}
	} else {
		credits, err := acceptedReleaseArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, preview.ProviderReleaseID)
		if err != nil {
			return err
		}
		if err := reactivateProviderArtistCredits(ctx, tx, state.fence.ProviderID, credits); err != nil {
			return fmt.Errorf("apply manual matching: reactivate retained release artists: %w", err)
		}
	}
	overridesByTrack := manualOverridesByTrack(assignments)
	appliedOverrides := make(map[uuid.UUID]bool)
	for _, assignment := range assignments {
		var recordingID uuid.UUID
		var medium, position int
		var displayedNumber string
		var trackAuthority int
		var trackFetchOrder int64
		var recordingTitle, recordingEvidence string
		err := tx.NewRaw(`SELECT t.recording_id,st.medium,st.position,st.displayed_number,st.authority,st.fetch_order,COALESCE(NULLIF(e.name,''),e.fields->>'title',''),e.field_evidence
			FROM provider_release_track t JOIN provider_source_release_track st ON st.provider_id=t.provider_id AND st.track_id=t.id
			LEFT JOIN provider_recording r ON r.provider_id=t.provider_id AND r.id=t.recording_id
			LEFT JOIN provider_source_entity e ON e.provider_source_id=st.provider_source_id AND e.provider_id=t.provider_id AND e.entity_kind='recording' AND e.provider_key=r.provider_key
			WHERE t.id=? AND t.provider_id=? AND st.release_id=? AND st.present=true AND st.provider_source_id=?`, assignment.ProviderTrackID, state.fence.ProviderID, preview.ProviderReleaseID, state.fence.ProviderSourceID).Scan(ctx, &recordingID, &medium, &position, &displayedNumber, &trackAuthority, &trackFetchOrder, &recordingTitle, &recordingEvidence)
		if err != nil || medium+1 != assignment.Medium || position+1 != assignment.Position {
			return ErrIncomingMatchConflict
		}
		var recordingKey string
		if err := tx.NewRaw(`SELECT provider_key FROM provider_recording WHERE provider_id=? AND id=?`, state.fence.ProviderID, recordingID).Scan(ctx, &recordingKey); err != nil {
			return err
		}
		positionValues := matchingPositionValues{
			DisplayedNumber: displayedNumber,
			DurationMS:      acceptedReleaseTrackLength(state.release.Fields, state.release.FieldEvidence, medium, position, recordingKey, trackAuthority, trackFetchOrder),
		}
		positionValues.MediumTitle, positionValues.MediumFormat = acceptedReleaseMediumValues(mediaField(state.release.Fields), state.release.FieldEvidence, medium, trackAuthority, trackFetchOrder)
		trackTitle := acceptedTrackTitle(state.release.Fields, medium, position, recordingKey)
		trackTitleField, trackTitleKey := "normalized_tracks", state.release.ProviderKey
		trackTitleEvidence, err := json.Marshal(state.release.FieldEvidence)
		if err != nil {
			return fmt.Errorf("manual matching: encode release title evidence: %w", err)
		}
		if trackTitle == "" {
			trackTitle = recordingTitle
			trackTitleField, trackTitleKey = "title", recordingKey
			trackTitleEvidence = json.RawMessage(recordingEvidence)
		}
		localTrackID, localRecordingID, recordingCreated, trackCreated, err := ensureLocalTrack(
			ctx, tx, state.fence.ProviderID, assignment.ProviderTrackID, recordingID, localReleaseID, medium, position, trackTitle, recordingTitle, positionValues, authority,
		)
		if err != nil {
			return err
		}
		if state.touchedTrackIDs != nil {
			*state.touchedTrackIDs = append(*state.touchedTrackIDs, localTrackID)
		}
		recordingCredits, err := acceptedRecordingArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, recordingID)
		if err != nil {
			return err
		}
		if recordingCreated {
			if err := writeManualMetadata(ctx, tx, "local_recording", localRecordingID, "title", recordingKey, state.fence.ProviderSourceID, state.fence.ProviderID, state.fence.AcceptedProjectionRevision, json.RawMessage(recordingEvidence)); err != nil {
				return err
			}
			if err := materializeMatchingArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, localRecordingID, "recording_artist", recordingCredits, "", state.fence.AcceptedProjectionRevision, true, bindings); err != nil {
				return err
			}
		} else if err := reactivateProviderArtistCredits(ctx, tx, state.fence.ProviderID, recordingCredits); err != nil {
			return fmt.Errorf("apply manual matching: reactivate retained recording artists: %w", err)
		}
		trackCreditEvidence, err := json.Marshal(map[string]catalogdb.FieldEvidence{"normalized_tracks": state.release.FieldEvidence["normalized_tracks"]})
		if err != nil {
			return err
		}
		credits, err := acceptedTrackArtistCredits(state.release.Fields, trackCreditEvidence, medium, position, recordingKey, state.release.ProviderKey)
		trackCreditOverride := credits != nil
		if credits == nil {
			credits = recordingCredits
		}
		if err != nil {
			return err
		}
		if trackCreated {
			if err := writeManualMetadata(ctx, tx, "local_track", localTrackID, trackTitleField, trackTitleKey, state.fence.ProviderSourceID, state.fence.ProviderID, state.fence.AcceptedProjectionRevision, trackTitleEvidence); err != nil {
				return err
			}
			if err := materializeMatchingArtistCredits(ctx, tx, state.fence.ProviderID, state.fence.ProviderSourceID, localTrackID, "track_artist", credits, "", state.fence.AcceptedProjectionRevision, true, bindings); err != nil {
				return err
			}
			origin := artistCreditOriginRecordingFallback
			if trackCreditOverride {
				origin = artistCreditOriginProviderPosition
			}
			if err := writeArtistCreditOrigin(ctx, tx, localTrackID, origin); err != nil {
				return err
			}
		} else if err := reactivateProviderArtistCredits(ctx, tx, state.fence.ProviderID, credits); err != nil {
			return fmt.Errorf("apply manual matching: reactivate retained position artists: %w", err)
		}
		if !appliedOverrides[assignment.ProviderTrackID] {
			override := overridesByTrack[assignment.ProviderTrackID]
			if err := applyManualTrackOverrides(ctx, tx, localTrackID, override.TitleOverride, override.ArtistOverrides); err != nil {
				return err
			}
			appliedOverrides[assignment.ProviderTrackID] = true
		}
		member, ok := state.currentMembers[assignment.FileMemberID]
		if !ok {
			return ErrIncomingMatchConflict
		}
		var variantID domain.MediaVariantID
		err = tx.NewRaw(`SELECT media_variant_id FROM source_work_variant_identity WHERE work_id=?`, member.WorkID).Scan(ctx, &variantID)
		if errors.Is(err, sql.ErrNoRows) || err == nil && variantID != member.FileMemberID {
			return ErrIncomingMatchConflict
		}
		if err != nil {
			return err
		}
		metadataResultID, err := sourceWorkMetadataResultID(ctx, tx, member.WorkID)
		if err != nil {
			return err
		}
		if err := attachTrackSource(ctx, tx, localTrackID, variantID, materializationAuthority{method: "manual"}, metadataResultID); err != nil {
			return err
		}
		if confirmed != nil {
			*confirmed = append(*confirmed, manualConfirmedLink{
				FileMemberID: assignment.FileMemberID, LocalTrackID: localTrackID,
				MediaVariantID: variantID,
			})
		}
	}
	return nil
}

func manualMatchingPublicationPositions(ctx context.Context, tx bun.Tx, releaseID uuid.UUID, touchedTrackIDs []uuid.UUID) ([]uuid.UUID, error) {
	query := `SELECT DISTINCT affected.id FROM release_track affected WHERE affected.release_id=?`
	args := []any{releaseID}
	if len(touchedTrackIDs) > 0 {
		query += ` OR affected.track_id IN (?)`
		args = append(args, bun.List(touchedTrackIDs))
	}
	query += ` ORDER BY affected.id`
	var positions []uuid.UUID
	if err := tx.NewRaw(query, args...).Scan(ctx, &positions); err != nil {
		return nil, fmt.Errorf("confirm manual matching: read publication positions: %w", err)
	}
	return positions, nil
}

func jsonEvidence(field string, source FrozenFieldSource) json.RawMessage {
	encoded, _ := json.Marshal(map[string]catalogdb.FieldEvidence{field: {Authority: source.Authority, FetchOrder: source.FetchOrder}})
	return encoded
}
