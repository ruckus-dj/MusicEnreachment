package persistence

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/uptrace/bun"
)

type publishedTraceKey struct{}
type publishedLoggerKey struct{}

// One synchronous repository call. A failed verification says nothing about
// the holder of a conflicting lock or the outcome of that transaction.
type publishedTrace struct {
	target, outcome           string
	owner, admitted, replayed bool
}

// Shared album guards also serve unrelated callers. Only annotate an
// enclosing Published Search, which reports the outcome at its boundary.
func publishedDestinationFailure(ctx context.Context, target string, err error) {
	if trace, _ := ctx.Value(publishedTraceKey{}).(*publishedTrace); trace != nil && deliverydiagnostic.SQLStateOf(err) == "55P03" {
		trace.target = target
	}
}

func publishedLockFailure(ctx context.Context, target string, err error) {
	if deliverydiagnostic.SQLStateOf(err) != "55P03" {
		return
	}
	if trace, _ := ctx.Value(publishedTraceKey{}).(*publishedTrace); trace != nil {
		trace.target = target
		return
	}
	trace := publishedTrace{target: target}
	trace.log(ctx, nil, "unknown", err)
}

func (d *publishedTrace) observe(score PublishedChangeScorer) PublishedChangeScorer {
	return func(ctx context.Context, code string, album PublishedAlbum) (PublishedSearchResult, error) {
		admit := album.AdmitEdition
		album.AdmitEdition = func(digest string) error {
			err := admit(digest)
			switch err {
			case nil:
				d.admitted = true
			case errEditionReplay, ErrEditionScoreBlocked:
				d.replayed = true
			default:
				publishedLockFailure(ctx, "score_schedule_nowait", err)
			}
			return err
		}
		return score(ctx, code, album)
	}
}

func (d *publishedTrace) log(ctx context.Context, db bun.IDB, phase string, err error) {
	conflict := d.target != "" || deliverydiagnostic.SQLStateOf(err) == "55P03"
	if phase == "provider_admission" && !conflict {
		return
	}
	_, top := db.(*bun.DB)
	commit := "unconfirmed"
	if top && phase == "complete" && err == nil {
		commit = "completion"
	}
	attrs := []slog.Attr{slog.String("phase", phase)}
	if phase != "provider_admission" {
		attrs = append(attrs, slog.Bool("owner_verified", d.owner))
	}
	if stamp, ok := deliverydiagnostic.ExecutionStampFromContext(ctx); ok {
		attrs = append(attrs, slog.String("diagnostic_ref", stamp.Reference()), slog.Int("river_attempt", stamp.Attempt))
	} else if !conflict {
		return
	}
	if phase == "score" {
		if d.outcome == "" {
			d.outcome = "unknown"
		}
		// A positive search returns a proposal only. The schedule retains
		// misses and failures even when runEditionTx returns a rejection.
		if top && d.admitted && (d.outcome == "miss" && err == nil ||
			d.outcome == "failed" && errors.Is(err, ErrEditionScoreBlocked) && !errors.Is(err, ErrEditionOutcomeWrite)) {
			commit = d.outcome
		}
		attrs = append(attrs, slog.Bool("admitted", d.admitted), slog.Bool("replayed", d.replayed), slog.String("score_outcome", d.outcome))
	}
	if conflict {
		if d.target == "" {
			d.target = "other"
		}
		attrs = append(attrs, slog.String("sqlstate", "55P03"), slog.String("lock_target", d.target))
	}
	logger, _ := ctx.Value(publishedLoggerKey{}).(*slog.Logger)
	if logger == nil {
		logger = slog.Default()
	}
	if phase == "unknown" {
		logger.LogAttrs(ctx, slog.LevelInfo, "matching lock conflict", attrs...)
		return
	}
	if phase != "provider_admission" {
		attrs = append(attrs, slog.String("commit", commit), slog.Bool("success", err == nil))
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "published search", attrs...)
}

func (d *publishedTrace) result(a *editionAttempt, result PublishedSearchResult, err error) {
	switch {
	case a.replayed || d.admitted && a.miss:
		d.outcome = "miss"
	case (d.admitted || d.replayed) && a.failure != nil:
		d.outcome = "failed"
	case d.admitted && err == nil && result.Target != uuid.Nil && len(result.Pairs) > 0:
		d.outcome = "positive"
	}
}
