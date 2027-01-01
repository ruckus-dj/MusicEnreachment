package persistence

import (
	"context"
	"log/slog"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
)

// Partition the time after the locked reread returns, including rollback
// on failure. Emit only after the transaction releases its locks.
type fallbackPublishTail struct {
	start, since time.Time
	step, failed string
	elapsed      []slog.Attr
}

func (o *fallbackPublishTail) enter(step string) {
	if o == nil {
		return
	}
	now := time.Now()
	if o.start.IsZero() {
		o.start = now
	} else {
		o.elapsed = append(o.elapsed, slog.Int64(o.step+"_us", now.Sub(o.since).Microseconds()))
	}
	o.since, o.step = now, step
}

func (o *fallbackPublishTail) closeTx(err error) {
	if o.start.IsZero() {
		return
	}
	if err != nil {
		o.failed = o.step
	}
	o.enter("tx_finish")
}

func (o *fallbackPublishTail) log(ctx context.Context, changed bool, err error) {
	if o.start.IsZero() {
		return
	}
	o.enter("")
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		return
	}
	if err != nil && o.failed == "" {
		o.failed = "tx_finish"
	}
	slog.LogAttrs(ctx, slog.LevelInfo, "matching fallback publish tail", append(o.elapsed,
		slog.String("diagnostic_ref", stamp.Reference()), slog.Bool("changed", changed),
		slog.Bool("context_done", ctx.Err() != nil), slog.String("failed_step", o.failed),
		slog.Int64("tail_us", o.since.Sub(o.start).Microseconds()))...)
}

// Durations partition one multi-stage read, including the unfinished step.
// Counts include repeated projections. Sizes refer to canonical fields, not wire bytes.
type fallbackPassObservation struct {
	start, since time.Time
	step         int
	elapsed      [len(fallbackPassSteps)]time.Duration
}

const (
	fallbackFacts = iota
	fallbackReleases
	fallbackRanking
	fallbackRecordings
	fallbackProjection
	fallbackMaterializationStep
	fallbackDigest
)

var fallbackPassSteps = [...]string{"facts", "releases", "ranking", "recordings", "projection", "materialization", "digest"}

func (o *fallbackPassObservation) next(step int) {
	if o == nil {
		return
	}
	now := time.Now()
	o.elapsed[o.step] += now.Sub(o.since)
	o.step, o.since = step, now
}

func (o *fallbackPassObservation) finish(ctx context.Context, input *CurrentFallbackCalculationInput, planned int, phase string, commitRead bool) {
	o.next(o.step)
	total := o.since.Sub(o.start)
	if total < time.Second && ctx.Err() == nil {
		return
	}
	stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx)
	if !ok {
		return
	}
	attrs := o.attributes(input, planned)
	slog.LogAttrs(ctx, slog.LevelInfo, "matching fallback graph pass", append(attrs,
		slog.String("diagnostic_ref", stamp.Reference()), slog.Bool("scoring_phase", phase == MatchingAcquisitionCurrentFallbackCalculation),
		slog.Bool("commit_reread", commitRead), slog.Bool("context_done", ctx.Err() != nil), slog.Int64("pass_us", total.Microseconds()))...)
}

func (o *fallbackPassObservation) attributes(input *CurrentFallbackCalculationInput, planned int) []slog.Attr {
	var releases, tracks, credits, recordings, releaseBytes, recordingBytes, peak, maxTracks int
	releaseKeys, recordingKeys := make(map[string]struct{}), make(map[string]struct{})
	for i := range input.Stages {
		p := &input.Stages[i].Projection
		peak = max(peak, len(p.Releases))
		releases += len(p.Releases)
		for j := range p.Releases {
			r := &p.Releases[j]
			releaseKeys[r.ProviderKey] = struct{}{}
			maxTracks = max(maxTracks, len(r.Tracks))
			releaseBytes += len(r.Fields)
			tracks += len(r.Tracks)
			credits += len(r.Credits)
			for k := range r.Tracks {
				credits += len(r.Tracks[k].ScoringCredits)
			}
		}
		for j := range p.ProjectionEntities {
			e := &p.ProjectionEntities[j]
			if e.Kind == "recording" {
				recordingKeys[e.ProviderKey] = struct{}{}
				recordings++
				recordingBytes += len(e.Fields)
			}
		}
	}
	attrs := []slog.Attr{
		slog.Int("planned_stages", planned), slog.Int("complete_stages", len(input.Stages)),
		slog.String("last_step", fallbackPassSteps[o.step]), slog.Int("peak_releases", peak),
		slog.Int("release_refs", releases), slog.Int("recording_refs", recordings),
		slog.Int("unique_releases", len(releaseKeys)), slog.Int("unique_recordings", len(recordingKeys)),
		slog.Int("max_positions", maxTracks), slog.Int("positions", tracks), slog.Int("release_and_scoring_credits", credits),
		slog.Int("release_field_bytes", releaseBytes), slog.Int("recording_field_bytes", recordingBytes),
	}
	for i, name := range fallbackPassSteps {
		attrs = append(attrs, slog.Int64(name+"_us", o.elapsed[i].Microseconds()))
	}
	return attrs
}
