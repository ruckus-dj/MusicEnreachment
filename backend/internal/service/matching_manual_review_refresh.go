package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type canonicalManualReviewRefreshStore interface {
	LoadCanonicalManualMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift) (persistence.ManualMatchingRunSnapshot, bool, error)
	PublishCanonicalManualMatchingReviewRefresh(context.Context, persistence.MatchingCanonicalReviewDrift, persistence.ManualMatchingRunSnapshot, persistence.IncomingMatchEvaluation) (bool, error)
}

// refreshCanonicalManual never reacquires provider evidence or changes authority.
// If the original scope or current graph cannot prove a replacement, it leaves
// the caller to mark the existing review stale.
func (detector *ArtistMatchingReviewRefreshDetector) refreshCanonicalManual(ctx context.Context, drift persistence.MatchingCanonicalReviewDrift) (bool, error) {
	store, ok := detector.candidates.(canonicalManualReviewRefreshStore)
	if !ok || (drift.AuthorityMode != "automatic" && drift.AuthorityMode != "manual") || detector.evaluator == nil {
		return false, nil
	}
	reader, ok := detector.evaluator.provider.(matchingCanonicalSnapshotReader)
	if !ok || detector.evaluator.config == nil {
		return false, nil
	}
	snapshot, found, err := store.LoadCanonicalManualMatchingReviewRefresh(ctx, drift)
	if err != nil || !found {
		return false, err
	}
	if snapshot.GroupID != drift.GroupID || snapshot.RequestID == uuid.Nil || snapshot.RunID == uuid.Nil ||
		snapshot.LookupOperationID == uuid.Nil || snapshot.SelectedReleaseMBID == uuid.Nil || snapshot.Pending ||
		snapshot.CacheKey != "release-lookup:"+strings.ToLower(snapshot.SelectedReleaseMBID.String()) ||
		snapshot.AcceptedProviderSourceID == uuid.Nil || snapshot.AcceptedConfigurationID == "" ||
		len(snapshot.AcceptedPayloadSHA256) != sha256.Size*2 || len(snapshot.AcceptedProjectionSHA256) != sha256.Size*2 {
		return false, nil
	}
	if _, err := hex.DecodeString(snapshot.AcceptedPayloadSHA256); err != nil {
		return false, nil
	}
	if _, err := hex.DecodeString(snapshot.AcceptedProjectionSHA256); err != nil {
		return false, nil
	}
	config, err := detector.evaluator.config.GetMusicBrainzConfig(ctx)
	if err != nil {
		return false, err
	}
	if config.Identity != snapshot.AcceptedConfigurationID {
		return false, nil
	}
	graph, err := reader.GetCanonicalMusicBrainzMatchingSnapshot(ctx, musicBrainzEndpoint(config), config.Identity,
		[]string{snapshot.SelectedReleaseMBID.String()}, nil)
	if err != nil {
		return false, canonicalReviewGraphReadError(ctx, err)
	}
	if len(graph.Releases) != 1 || graph.Releases[0].ProviderKey != snapshot.SelectedReleaseMBID.String() ||
		!graph.Releases[0].Complete || graph.CanonicalDependencies == nil {
		return false, nil
	}
	current := snapshot
	current.CanonicalDependencies = graph.CanonicalDependencies
	if !manualCanonicalReceiptMatches(current, graph) {
		return false, nil
	}
	prepared, err := detector.evaluator.prepareManualReleaseReview(ctx, current, graph, &drift.EvaluationRevision)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, errManualReviewUnprovable) {
			return false, nil
		}
		return false, err
	}
	_, err = store.PublishCanonicalManualMatchingReviewRefresh(ctx, drift, snapshot, prepared.evaluation)
	if err != nil {
		return false, err
	}
	return true, nil
}
