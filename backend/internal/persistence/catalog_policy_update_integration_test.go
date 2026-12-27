//go:build integration

package persistence

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestUpdateCatalogPoliciesConcurrentInsertPostgreSQL(t *testing.T) {
	t.Parallel()
	db := testpostgres.OpenMigrated(t)
	repo := NewSetupManagerRepository(db)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	expected, err := repo.ReadCatalogPolicies(ctx)
	if err != nil || !slices.Equal(expected, []CatalogPolicy{
		{Code: "musicbrainz", Priority: 10, Enabled: true},
		{Code: "local", Priority: 20, Enabled: true},
	}) {
		t.Fatalf("empty catalog defaults = %+v, %v", expected, err)
	}
	desired := []CatalogPreference{{Code: "local", Enabled: true}, {Code: "musicbrainz", Enabled: true}}

	// No policy row exists to lock. An ordinary INSERT must block the table
	// lock until its new switch is visible to the optimistic comparison.
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(ctx, `INSERT INTO catalog_policy(code,priority,enabled,search_interval_hours)
		VALUES ('musicbrainz',10,false,37)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- repo.UpdateCatalogPolicies(ctx, expected, desired) }()
	for {
		var waiting bool
		if err := writer.NewRaw(`SELECT EXISTS (SELECT FROM pg_locks
			WHERE relation='catalog_policy'::regclass AND mode='ShareRowExclusiveLock'
			AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("update returned before writer committed: %v", err)
		default:
		}
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrCatalogPolicyConflict) {
		t.Fatalf("stale update = %v, want conflict", err)
	}
	var intact bool
	if err := db.NewRaw(`SELECT count(*)=1 AND bool_and(code='musicbrainz' AND priority=10 AND NOT enabled
		AND search_interval_hours=37) FROM catalog_policy`).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("conflict changed stored policies: intact=%t, %v", intact, err)
	}

	current, err := repo.ReadCatalogPolicies(ctx)
	if err != nil {
		t.Fatal(err)
	}
	desired[1].Enabled = false
	stale := slices.Clone(current)
	stale[1].Priority++
	if err := repo.UpdateCatalogPolicies(ctx, stale, desired); !errors.Is(err, ErrCatalogPolicyConflict) {
		t.Fatalf("changed priority = %v, want conflict", err)
	}
	if err := repo.UpdateCatalogPolicies(ctx, current, desired); err != nil {
		t.Fatal(err)
	}
	got, err := repo.ReadCatalogPolicies(ctx)
	if err != nil || !slices.Equal(got, []CatalogPolicy{
		{Code: "local", Priority: 10, Enabled: true},
		{Code: "musicbrainz", Priority: 20, Enabled: false},
	}) {
		t.Fatalf("updated policies = %+v, %v", got, err)
	}
	var hours int
	if err := db.NewRaw(`SELECT search_interval_hours FROM catalog_policy WHERE code='musicbrainz'`).Scan(ctx, &hours); err != nil || hours != 37 {
		t.Fatalf("MusicBrainz search interval = %d, %v", hours, err)
	}

	// Interval-only edits after GET must neither invalidate the expected
	// order nor be overwritten when the switch is saved.
	if _, err := db.ExecContext(ctx, `UPDATE catalog_policy SET search_interval_hours =
		CASE code WHEN 'musicbrainz' THEN 41 ELSE 53 END`); err != nil {
		t.Fatal(err)
	}
	desired[1].Enabled = true
	if err := repo.UpdateCatalogPolicies(ctx, got, desired); err != nil {
		t.Fatal(err)
	}
	if err := db.NewRaw(`SELECT count(*)=2 AND bool_and(enabled AND (
		(code='musicbrainz' AND priority=20 AND search_interval_hours=41) OR
		(code='local' AND priority=10 AND search_interval_hours=53))) FROM catalog_policy`).Scan(ctx, &intact); err != nil || !intact {
		t.Fatalf("toggle changed priorities or intervals: intact=%t, %v", intact, err)
	}
}
