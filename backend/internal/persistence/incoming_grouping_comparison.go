package persistence

import (
	"context"
	"database/sql"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/uptrace/bun"
)

type groupingViewKey struct{}

// WithGroupingViewComparison lets the production compute compare its own
// reconcile inputs. Other callbacks have no known projection.
func WithGroupingViewComparison(ctx context.Context, compare func(context.Context, IncomingGroupingPartition, bool) string) context.Context {
	return context.WithValue(ctx, groupingViewKey{}, compare)
}

func normalizeGroupingTimes(c IncomingGroupingCapture) IncomingGroupingCapture {
	c.Mtime = fileversion.NormalizeMTime(c.Mtime)
	for _, field := range []**time.Time{&c.ProbeInspectedAt, &c.MetadataObservedAt, &c.FingerprintCalculatedAt} {
		if *field != nil {
			*field = new(fileversion.NormalizeMTime(**field))
		}
	}
	return c
}

// Isolate the last reader input from callbacks that edit their arguments.
// JSON would omit tag encoding, linkage and non-audio readiness.
func freezeGroupingInput(ctx context.Context, p IncomingGroupingPartition) IncomingGroupingPartition {
	p.State = IncomingGroupingState{}
	p.Captures = slices.Clone(p.Captures)
	for i, c := range p.Captures {
		if ctx.Err() != nil {
			return IncomingGroupingPartition{}
		}
		c.Identification.Recordings = slices.Clone(c.Identification.Recordings)
		c.Identification.Releases = slices.Clone(c.Identification.Releases)
		c.AcoustIDScores = maps.Clone(c.AcoustIDScores)
		c.Tags, c.TagEncoding = slices.Clone(c.Tags), slices.Clone(c.TagEncoding)
		c.ProbeResult, c.MetadataProvenance = slices.Clone(c.ProbeResult), slices.Clone(c.MetadataProvenance)
		c.VariantID, c.MediaVariantID = copyTransitionValue(c.VariantID), copyTransitionValue(c.MediaVariantID)
		c.CaptureAnalysisID, c.MetadataWinner = copyTransitionValue(c.CaptureAnalysisID), copyTransitionValue(c.MetadataWinner)
		c.ProbeWinner, c.ProbeVersion = copyTransitionValue(c.ProbeWinner), copyTransitionValue(c.ProbeVersion)
		c.ProbePolicy = copyTransitionValue(c.ProbePolicy)
		c.Fingerprint, c.FingerprintResultID = copyTransitionValue(c.Fingerprint), copyTransitionValue(c.FingerprintResultID)
		c.FingerprintWinner, c.FingerprintDuration = copyTransitionValue(c.FingerprintWinner), copyTransitionValue(c.FingerprintDuration)
		c.FingerprintVersion, c.FingerprintBanner = copyTransitionValue(c.FingerprintVersion), copyTransitionValue(c.FingerprintBanner)
		c.FingerprintAlgorithmNamespace = copyTransitionValue(c.FingerprintAlgorithmNamespace)
		c.FingerprintAlgorithmID = copyTransitionValue(c.FingerprintAlgorithmID)
		c.FingerprintParserVersion = copyTransitionValue(c.FingerprintParserVersion)
		p.Captures[i] = normalizeGroupingTimes(c)
	}
	p.Groups = slices.Clone(p.Groups)
	for i, g := range p.Groups {
		if ctx.Err() != nil {
			return IncomingGroupingPartition{}
		}
		g.Members, g.UnreadyMembers = slices.Clone(g.Members), slices.Clone(g.UnreadyMembers)
		g.Locations, g.Diagnostics = slices.Clone(g.Locations), slices.Clone(g.Diagnostics)
		p.Groups[i] = g
	}
	return p
}

// The two SQL reads use the same order. Only an exact match can skip
// rebuilding the service projection. WorkID in a saved fence is read-time.
func (before IncomingGroupingPartition) compare(ctx context.Context, after IncomingGroupingPartition) (result string) {
	defer func() {
		if ctx.Err() != nil {
			result = "unconfirmed"
		}
	}()
	persisted := len(before.Groups) != len(after.Groups)
	changed := len(before.Captures) != len(after.Captures)
	for i, old := range before.Groups {
		if ctx.Err() != nil || persisted {
			break
		}
		g := after.Groups[i]
		persisted = old.ID != g.ID || !incomingGroupingGroupsEqual(old, g)
		if !persisted && !changed {
			for j, l := range g.Locations {
				if old.Locations[j].WorkID != l.WorkID {
					changed = true
					break
				}
			}
		}
	}
	for i, old := range before.Captures {
		if ctx.Err() != nil || persisted || changed {
			break
		}
		changed = !reflect.DeepEqual(old, normalizeGroupingTimes(after.Captures[i]))
	}
	if !changed && !persisted {
		return "equal"
	}
	compare, ok := ctx.Value(groupingViewKey{}).(func(context.Context, IncomingGroupingPartition, bool) string)
	if !ok || ctx.Err() != nil {
		return "unconfirmed"
	}
	return compare(ctx, after, persisted)
}

type groupingTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)

type groupingObservation struct {
	timeout groupingTimeout
	before  IncomingGroupingPartition
	conn    bun.Conn
	tx      bun.Tx
	ctx     context.Context
	cancel  context.CancelFunc
	need    time.Duration
	pinned  bool
}

// Allow one more read within the measured three-read budget, with a small
// floor for connection setup. Leave time for the worker to settle the job.
func (repository *IncomingGroupingRepository) newGroupingObservation(ctx context.Context, readTime time.Duration) *groupingObservation {
	const reserve = 250 * time.Millisecond
	budget := min(max(readTime, 100*time.Millisecond), 2*time.Second)
	if limit := deliverydiagnostic.GroupingDeadline(ctx); !limit.IsZero() && time.Until(limit) <= budget+reserve {
		return &groupingObservation{}
	}
	ctx, cancel := repository.observationTimeout(ctx, budget)
	return &groupingObservation{ctx: ctx, cancel: cancel, need: budget / 3, timeout: repository.observationTimeout}
}

func (o *groupingObservation) enoughTime() bool {
	if o.ctx == nil {
		return false
	}
	end, _ := o.ctx.Deadline()
	return time.Until(end) > o.need && o.ctx.Err() == nil
}

func (o *groupingObservation) begin(db *bun.DB) {
	if !o.enoughTime() {
		return
	}
	stats := db.Stats()
	if stats.MaxOpenConnections > 0 && stats.MaxOpenConnections-stats.InUse < 2 {
		return
	}
	acquire, cancel := o.timeout(o.ctx, 40*time.Millisecond)
	defer cancel()
	var err error
	o.conn, err = db.Conn(acquire)
	if err != nil {
		return
	}
	// A concurrent checkout may have consumed the spare during acquisition.
	stats = db.Stats()
	if !o.enoughTime() || stats.MaxOpenConnections > 0 && stats.InUse >= stats.MaxOpenConnections {
		o.release()
		return
	}
	o.tx, err = o.conn.BeginTx(o.ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		o.release()
	}
}

func (o *groupingObservation) release() bool {
	ok := true
	if o.conn.Conn != nil {
		if o.tx.Tx != nil {
			ok = o.tx.Rollback() == nil
		}
		ok = o.conn.Close() == nil && ok
		o.conn = bun.Conn{}
	}
	return ok
}

func (o *groupingObservation) close() {
	o.release()
	if o.cancel != nil {
		o.cancel()
	}
}

// First statement of the reader pins committed data while the publisher
// holds the singleton FOR UPDATE. An ordinary SELECT does not wait on it.
func (o *groupingObservation) pin(after int64) {
	if !o.enoughTime() || o.tx.Tx == nil {
		return
	}
	ctx, cancel := o.timeout(o.ctx, 40*time.Millisecond)
	defer cancel()
	var state IncomingGroupingState
	err := o.tx.NewRaw("SELECT revision, needs_refresh FROM incoming_grouping_state WHERE singleton=true").
		Scan(ctx, &state.Revision, &state.NeedsRefresh)
	o.pinned = err == nil && ctx.Err() == nil && state.Revision == after && state.NeedsRefresh
}

// Called only after RunInTx has rolled back the conflicting publication.
func (o *groupingObservation) result() string {
	if !o.pinned || !o.enoughTime() {
		return "unconfirmed"
	}
	captures, err := loadIncomingGroupingCaptures(o.ctx, o.tx)
	if err != nil {
		return "unconfirmed"
	}
	groups, err := loadIncomingGroupingGroups(o.ctx, o.tx)
	if !o.release() || err != nil || o.ctx.Err() != nil {
		return "unconfirmed"
	}
	return o.before.compare(o.ctx, IncomingGroupingPartition{Captures: captures, Groups: groups})
}
