package persistence

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Preview and preparation share a short-lived lookup. Only the guard owns
// the approved receipt for the lifetime of the installation.
type metadataLyricsPlan struct {
	key     string
	intent  MetadataSourceIntent
	version uuid.UUID
	state   string
	current PublicationAssetCurrentInput
	input   PublicationInputs
	root    string
}

func retainedMetadataLyrics(tags map[string][]string, enabled bool) MetadataSourceLyrics {
	result := MetadataSourceLyrics{State: "absent", Effect: "none"}
	if len(tags["LYRICS"]) != 0 && tags["LYRICS"][0] != "" {
		result.State, result.Effect = "found", "keep"
	}
	if !enabled {
		result.State = "disabled"
	}
	return result
}

func metadataLyricsFailure(current PublicationAssetCurrentInput, witness PublicationCurrentWitness, warning string) PublicationPreparedLyrics {
	if witness.IncompatibleLyrics(current.LyricsMode) {
		return PublicationPreparedLyrics{Source: "none", Mode: current.LyricsMode, WarningCode: warning}
	}
	return PublicationPreparedLyrics{Source: "none", KeepCurrent: true, WarningCode: warning}
}

// A genre edit invalidates the preview and guard, but leaves the provider query intact.
func metadataLyricsLookupDigest(current PublicationAssetCurrentInput) string {
	current.LyricsRevision = 0
	return PublicationFirstLyricsInputDigest(current)
}

func (inputs *metadataSourceInputs) projectLyrics(ctx context.Context, tx bun.Tx, file *LibraryPublicationCurrent,
	key MetadataSourceKey, desired map[string][]string, diff *MetadataSourceFileDiff, step *metadataSourceStep,
) error {
	witness := PublicationCurrentWitness{
		Generation: diff.Generation, Tags: file.Metadata.Tags, Assets: file.Assets,
		RelativePath: diff.BeforePath, Ownership: file.Ownership.Identity, AudioFacts: file.Audio.Facts,
	}
	input := PublicationInputs{
		DesiredTags: desired, ProviderTags: &PublicationProviderTagInput{CheckLyrics: true, Current: witness},
		Rewrite: &PublicationRewriteInput{CurrentGeneration: diff.Generation, RelativePath: diff.BeforePath,
			Ownership: witness.Ownership, AudioFacts: witness.AudioFacts},
	}
	attempt := &TrackPublicationAttempt{Epoch: step.epoch, PositionID: step.position, ExpectedGeneration: &diff.Generation}
	current, err := readAssetInputForEdition(ctx, tx, attempt, input, &step.choice)
	if err != nil {
		return err
	}
	digest := PublicationFirstLyricsInputDigest(current)
	hash, err := metadataDigest("metadata-lyrics-v1", inputs.intent, step.position, step.epoch, diff.Generation, key, metadataLyricsLookupDigest(current))
	if err != nil {
		return err
	}
	plan := &step.lyrics
	*plan = metadataLyricsPlan{key: "metadata:" + hash, intent: inputs.intent, current: current, input: input, root: inputs.Output.Root}
	receipt, err := plan.resolve(ctx, tx, inputs.lockLyrics, diff)
	if err != nil {
		return err
	}
	if receipt.KeepCurrent && receipt.WarningCode == "" && diff.Lyrics.State == "absent" &&
		file.InitialLyrics != nil && file.InitialLyrics.ResolutionWarningCode == "lyrics_instrumental" &&
		current.LyricsLookupKey != "" && file.InitialLyrics.LookupKey == current.LyricsLookupKey {
		diff.Lyrics.State = "instrumental"
	}
	plan.state = diff.Lyrics.State
	inputs.Projections = append(inputs.Projections, plan.key, plan.version, digest, receipt)
	if diff.Lyrics.Effect == "pending" {
		return nil
	}
	receipt.InputDigest = digest
	step.approval.Lyrics = receipt
	if !step.approval.acceptsLyrics(current, witness) {
		return ErrPublicationAdmissionConflict
	}
	output, _, err := input.ProviderOutput(&receipt)
	if err != nil {
		return err
	}
	diff.Tags = metadataTagChanges(witness.Tags, output)
	if _, changed := diff.Tags["LYRICS"]; changed {
		diff.Lyrics.Effect = "remove"
		if len(output["LYRICS"]) != 0 {
			diff.Lyrics.Effect = "replace"
		}
	}
	return nil
}

func (plan *metadataLyricsPlan) resolve(ctx context.Context, tx bun.Tx, lock bool, diff *MetadataSourceFileDiff) (PublicationPreparedLyrics, error) {
	current, witness := plan.current, plan.input.ProviderTags.Current
	diff.Lyrics = retainedMetadataLyrics(witness.Tags, current.LRCLIBEnabled)
	keep := PublicationPreparedLyrics{Source: "none", KeepCurrent: true}
	if current.KeepLyrics {
		return keep, nil
	}
	match := current.LyricsMatch
	if match.Duration > 0 && current.LyricsLookupKey == PublicationLyricsKey(match, current.LyricsMode) &&
		!witness.IncompatibleLyrics(current.LyricsMode) {
		return keep, nil
	}
	if strings.TrimSpace(match.Title) == "" || strings.TrimSpace(match.Artist) == "" {
		diff.Lyrics.State = "failed"
		return metadataLyricsFailure(current, witness, "lyrics_lookup_metadata_incomplete"), nil
	}
	// A media CacheOnly hit has no freshness guarantee. Only an unexpired
	// preparation for these exact inputs can stand in for a provider reply.
	var row PublicationLyricsLookup
	query := tx.NewSelect().Model(&row).Where("metadata_intent IS NOT NULL AND lookup_key=? AND position_id=? AND current_generation=?",
		plan.key, diff.PositionID, diff.Generation).Where("(state IN ('queued','running') OR " + metadataLyricsFreshSQL + ")")
	if lock {
		query = query.For("UPDATE")
	}
	err := query.Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		diff.Lyrics = MetadataSourceLyrics{State: "needsPreparation", Effect: "pending"}
		return PublicationPreparedLyrics{}, nil
	}
	if err != nil {
		return PublicationPreparedLyrics{}, err
	}
	if row.MetadataIntent == nil || *row.MetadataIntent != plan.intent {
		return PublicationPreparedLyrics{}, ErrPublicationAdmissionConflict
	}
	plan.version = row.ID
	switch row.State {
	case PublicationLyricsLookupQueued, PublicationLyricsLookupRunning:
		diff.Lyrics = MetadataSourceLyrics{State: "preparing", Effect: "pending"}
		return PublicationPreparedLyrics{}, nil
	case PublicationLyricsLookupFailed:
		diff.Lyrics.State, diff.Lyrics.Retryable = "failed", true
		return metadataLyricsFailure(current, witness, "lyrics_lookup_failed"), nil
	case PublicationLyricsLookupReady:
		if row.MetadataResult == nil || !plan.validReply(*row.MetadataResult) {
			return PublicationPreparedLyrics{}, ErrPublicationAdmissionConflict
		}
		reply := *row.MetadataResult
		if reply.KeepCurrent {
			return keep, nil
		}
		diff.Lyrics.State = "absent"
		if reply.Lyrics != "" {
			diff.Lyrics.State = "found"
		} else if reply.WarningCode == "lyrics_instrumental" {
			diff.Lyrics.State = "instrumental"
		}
		return reply, nil
	default:
		return PublicationPreparedLyrics{}, ErrPublicationAdmissionConflict
	}
}

func (plan metadataLyricsPlan) validReply(reply PublicationPreparedLyrics) bool {
	match := plan.current.LyricsMatch
	if match.Duration <= 0 {
		match.Duration = reply.MeasuredDuration
	} else if reply.MeasuredDuration != 0 {
		return false
	}
	if match.Duration <= 0 {
		return false
	}
	key := PublicationLyricsKey(match, plan.current.LyricsMode)
	witness := plan.input.ProviderTags.Current
	if key == plan.current.LyricsLookupKey && !witness.IncompatibleLyrics(plan.current.LyricsMode) {
		return reply == (PublicationPreparedLyrics{Source: "none", KeepCurrent: true, MeasuredDuration: match.Duration})
	}
	return reply.Mode == plan.current.LyricsMode && reply.InputDigest == "" &&
		reply.LookupKey == key && reply.validProviderLyrics(witness)
}

func (g MetadataSourceGuard) acceptsLyrics(current PublicationAssetCurrentInput, witness PublicationCurrentWitness) bool {
	return g.Lyrics.InputDigest == PublicationFirstLyricsInputDigest(current) && current.acceptsProviderLyrics(&g.Lyrics, witness)
}

func approvedMetadataLyrics(ctx context.Context, tx bun.Tx, attempt *TrackPublicationAttempt, input PublicationInputs,
	current PublicationAssetCurrentInput,
) (*PublicationPreparedLyrics, error) {
	provider := input.ProviderTags
	if provider == nil || provider.Refresh == nil || provider.Refresh.MetadataRequestID == uuid.Nil {
		return nil, nil
	}
	g, err := readMetadataGuard(ctx, tx, attempt.PositionID)
	if err != nil {
		return nil, err
	}
	if g == nil || !g.acceptsLyrics(current, provider.Current) || !g.Matches(attempt.Epoch, attempt.PositionID, provider, input.DesiredTags) {
		return nil, ErrPublicationAssetPreparationConflict
	}
	return &g.Lyrics, nil
}
