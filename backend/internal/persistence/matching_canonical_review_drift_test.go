//go:build integration

package persistence

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/google/uuid"
	appsettings "github.com/ruckus/MusicEnreachment/backend/internal/settings"
	"github.com/ruckus/MusicEnreachment/backend/internal/testpostgres"
	"github.com/uptrace/bun"
)

func TestMatchingCanonicalReviewDrift(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	cache := NewProviderCacheRepository(db)
	provider := Provider{ID: uuid.New(), Code: "musicbrainz"}
	if err := cache.CreateProvider(ctx, &provider); err != nil {
		t.Fatal(err)
	}
	source := ProviderSource{ID: uuid.New(), ProviderID: provider.ID, Namespace: "drift", Endpoint: "https://example.test/ws/2", ConfigurationIdentity: "config"}
	if err := cache.CreateProviderSource(ctx, &source); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO app_setting(setting_name,setting_value) VALUES ('musicbrainz_config_identity','config') ON CONFLICT (setting_name) DO UPDATE SET setting_value=EXCLUDED.setting_value`)
	groups := []uuid.UUID{uuid.New(), uuid.New()}
	keys := []string{uuid.NewString(), uuid.NewString()}
	missingRecording := uuid.NewString()
	var absentDeps MatchingCanonicalDependencies
	for i, group := range groups {
		member := uuid.New()
		exec(`INSERT INTO incoming_group(id,revision) VALUES (?, 'group-rev')`, group)
		exec(`INSERT INTO incoming_group_member(group_id,variant_id,ready) VALUES (?,?,true)`, group, member)
		deps := MatchingCanonicalDependencies{SchemaVersion: 1, Scope: MatchingCanonicalScope{ProviderSourceID: source.ID, ConfigurationIdentity: "config"}, Entities: []MatchingCanonicalEntityRef{{Kind: "artist", MBID: keys[i], ContentRevision: 1}}, Discographies: []MatchingCanonicalDiscographyRef{}}
		if i == 0 {
			deps.Entities = append(deps.Entities, MatchingCanonicalEntityRef{Kind: "recording", MBID: missingRecording, Absent: true})
			absentDeps = deps
		}
		encoded, err := json.Marshal(deps)
		if err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO incoming_match_evaluation(group_id,group_revision,groups_revision,grouping_epoch,policy_version,provider_source_id,provider_id,provider_configuration_identity,provider_fences,evaluation_revision,canonical_dependencies) VALUES (?,'group-rev','groups',0,'policy',?,?,'config','{}','eval',?::jsonb)`, group, source.ID, provider.ID, string(encoded))
		exec(`INSERT INTO incoming_match_evaluation_member(group_id,file_member_id,work_id) VALUES (?,?,?)`, group, member, uuid.New())
		exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'artist',?,'Artist','{}',1,1,1,now())`, source.ID, provider.ID, keys[i])
		if err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return insertMatchingCanonicalDependencyIndex(ctx, tx, group, "eval", &deps)
		}); err != nil {
			t.Fatal(err)
		}
	}
	repo := NewIncomingMatchCandidateRepository(db)
	list := func() []MatchingCanonicalReviewDrift {
		t.Helper()
		result, err := repo.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	exec(`UPDATE provider_source_entity SET last_successful_check_at=now() WHERE provider_source_id=?`, source.ID)
	if got := list(); len(got) != 0 {
		t.Fatalf("no-op detected drift: %+v", got)
	}
	exec(`UPDATE incoming_match_evaluation SET matching_authority_mode='automatic',
		evaluation_evidence='{"layout_pair_threshold":"0"}'::jsonb WHERE group_id=?`, groups[0])
	if got := list(); len(got) != 1 || got[0].GroupID != groups[0] {
		t.Fatalf("threshold mismatch: %+v", got)
	} else if marked, err := repo.MarkMatchingCanonicalReviewStale(ctx, got[0]); err != nil || marked {
		t.Fatalf("threshold alone must not mark canonical dependencies stale: marked=%v err=%v", marked, err)
	}
	exec(`UPDATE incoming_match_evaluation SET evaluation_evidence='{}'::jsonb WHERE group_id=?`, groups[0])
	validate := func() error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			return validateMatchingCanonicalDependenciesTx(ctx, tx, absentDeps)
		})
	}
	var absentRevision bool
	if err := db.NewRaw(`SELECT observed_revision IS NULL FROM incoming_match_canonical_dependency
		WHERE group_id=? AND entity_kind='recording' AND provider_key=?`, groups[0], missingRecording).Scan(ctx, &absentRevision); err != nil || !absentRevision {
		t.Fatalf("absent revision is not NULL: %v, %v", absentRevision, err)
	}
	if err := validate(); err != nil {
		t.Fatalf("absent recording is fresh: %v", err)
	}
	target := uuid.New()
	exec(`INSERT INTO musicbrainz_accepted_alias(provider_id,entity_kind,old_mbid,target_mbid,issue_target_mbid,provider_source_id,configuration_identity,issue_fetch_order) VALUES (?,'artist',?,?,?,?, 'config',1)`, provider.ID, keys[0], target, target, source.ID)
	if got := list(); len(got) != 1 || got[0].GroupID != groups[0] {
		t.Fatalf("accepted alias must affect only its dependent group: %+v", got)
	}
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("accepted alias must invalidate unchanged dependency: %v", err)
	}
	exec(`DELETE FROM musicbrainz_accepted_alias WHERE provider_id=? AND old_mbid=?`, provider.ID, keys[0])
	exec(`INSERT INTO provider_source_entity(provider_source_id,provider_id,entity_kind,provider_key,name,fields,authority,fetch_order,content_revision,last_successful_check_at) VALUES (?,?,'recording',?,'Recording','{}',1,1,1,now())`, source.ID, provider.ID, missingRecording)
	if got := list(); len(got) != 1 || got[0].GroupID != groups[0] {
		t.Fatalf("new recording must affect only its dependent group: %+v", got)
	}
	if err := validate(); !errors.Is(err, ErrMatchingCanonicalDependenciesStale) {
		t.Fatalf("new recording must invalidate absent dependency: %v", err)
	}
	exec(`DELETE FROM provider_source_entity WHERE provider_source_id=? AND entity_kind='recording' AND provider_key=?`, source.ID, missingRecording)
	exec(`DELETE FROM incoming_match_canonical_dependency WHERE group_id=? AND entity_kind='recording' AND provider_key=?`, groups[0], missingRecording)
	exec(`UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND provider_key=?`, source.ID, keys[0])
	got := list()
	if len(got) != 1 || got[0].GroupID != groups[0] {
		t.Fatalf("exact drift: %+v", got)
	}
	exec(`UPDATE provider_source_entity SET content_revision=1 WHERE provider_source_id=? AND provider_key=?`, source.ID, keys[0])
	marked, err := repo.MarkMatchingCanonicalReviewStale(ctx, got[0])
	if err != nil || marked {
		t.Fatalf("reverted drift: marked=%v err=%v", marked, err)
	}
	var before, after string
	if err := db.NewRaw(`SELECT (to_jsonb(h)-'canonical_review_stale')::text FROM incoming_match_evaluation h WHERE group_id=?`, groups[0]).Scan(ctx, &before); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE provider_source_entity SET content_revision=2 WHERE provider_source_id=? AND provider_key=?`, source.ID, keys[0])
	marked, err = repo.MarkMatchingCanonicalReviewStale(ctx, got[0])
	if err != nil || !marked {
		t.Fatalf("mark drift: marked=%v err=%v", marked, err)
	}
	if err := db.NewRaw(`SELECT (to_jsonb(h)-'canonical_review_stale')::text FROM incoming_match_evaluation h WHERE group_id=? AND canonical_review_stale`, groups[0]).Scan(ctx, &after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("mark changed review: before=%s after=%s", before, after)
	}
	exec(`UPDATE incoming_match_evaluation SET canonical_review_stale=false WHERE group_id=?`, groups[0])
	exec(`INSERT INTO incoming_group_matching_authority(group_id,mode,revision) VALUES (?,'manual',1)`, groups[0])
	marked, err = repo.MarkMatchingCanonicalReviewStale(ctx, got[0])
	if err != nil || marked {
		t.Fatalf("transferred authority: marked=%v err=%v", marked, err)
	}
	exec(`UPDATE incoming_match_canonical_dependency SET observed_revision=NULL WHERE group_id=?`, groups[1])
	if got = list(); len(got) != 2 {
		t.Fatalf("observed absence: %+v", got)
	}
	first, err := repo.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 1)
	if err != nil || len(first) != 1 {
		t.Fatalf("first page: %+v %v", first, err)
	}
	second, err := repo.ListMatchingCanonicalReviewDrift(ctx, first[0].GroupID, 1)
	if err != nil || len(second) != 1 || second[0].GroupID == first[0].GroupID {
		t.Fatalf("second page: %+v %v", second, err)
	}
	exec(`UPDATE incoming_match_evaluation SET matching_authority_mode='manual_review',group_revision='obsolete' WHERE group_id=?`, first[0].GroupID)
	if page, err := repo.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 1); err != nil || len(page) != 1 || page[0].GroupID != second[0].GroupID {
		t.Fatalf("obsolete manual review starved page: %+v %v", page, err)
	}
	exec(`UPDATE incoming_match_evaluation SET group_revision='group-rev' WHERE group_id=?`, first[0].GroupID)
	exec(`DELETE FROM incoming_match_evaluation_member WHERE group_id=?`, first[0].GroupID)
	if page, err := repo.ListMatchingCanonicalReviewDrift(ctx, uuid.Nil, 1); err != nil || len(page) != 1 || page[0].GroupID != second[0].GroupID {
		t.Fatalf("obsolete manual membership starved page: %+v %v", page, err)
	}
	exec(`UPDATE incoming_match_evaluation SET canonical_review_stale=true WHERE group_id=?`, first[0].GroupID)
	exec(`UPDATE incoming_match_canonical_dependency SET entity_kind='artist_discography',observed_revision=1 WHERE group_id=?`, second[0].GroupID)
	var artist string
	if err := db.NewRaw(`SELECT provider_key FROM incoming_match_canonical_dependency WHERE group_id=?`, second[0].GroupID).Scan(ctx, &artist); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO provider_artist_discography(provider_source_id,provider_id,configuration_identity,artist_mbid,release_count,completed_at,release_mbids,release_hints,content_revision,last_verified_at) VALUES (?,?,'config',?,0,now(),'[]','[]',1,now())`, source.ID, provider.ID, artist)
	if got := list(); len(got) != 0 {
		t.Fatalf("unchanged discography: %+v", got)
	}
	exec(`UPDATE provider_artist_discography SET content_revision=2 WHERE provider_source_id=? AND artist_mbid=?`, source.ID, artist)
	if got := list(); len(got) != 1 || got[0].GroupID != second[0].GroupID {
		t.Fatalf("discography drift: %+v", got)
	}
}

func TestMatchingCanonicalThresholdDriftPredicate(t *testing.T) {
	db := testpostgres.OpenMigrated(t)
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `DELETE FROM app_setting WHERE setting_name=?`, appsettings.MatchingPairThresholdKey); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, evidence, mode, authority string
		frozen                          bool
		want                            bool
	}{
		{"artist mismatch", `{"layout_pair_threshold":"0"}`, "automatic", "automatic", false, true},
		{"artist equivalent", `{"layout_pair_threshold":"0.700"}`, "automatic", "automatic", false, false},
		{"missing baseline", `{}`, "automatic", "automatic", false, false},
		{"malformed baseline", `{"layout_pair_threshold":"garbage"}`, "automatic", "automatic", false, false},
		{"manual evaluation", `{"layout_pair_threshold":"0"}`, "manual_review", "automatic", false, false},
		{"manual authority", `{"layout_pair_threshold":"0"}`, "automatic", "manual", false, false},
		{"frozen original", `{"frozen_publication":{"authority":{"intent":{"layout_target":{"pair_threshold":"0"}}}}}`, "automatic", "automatic", true, true},
		{"fallback replacement", `{"canonical_fallback_review":{"version":1,"pair_threshold":"0"}}`, "automatic", "automatic", true, true},
		{"malformed marker cannot fall back", `{"canonical_fallback_review":{"version":2,"pair_threshold":"0"},"frozen_publication":{"authority":{"intent":{"layout_target":{"pair_threshold":"0"}}}}}`, "automatic", "automatic", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got bool
			err := db.NewRaw(`WITH h AS (SELECT ?::jsonb AS evaluation_evidence, ?::text AS matching_authority_mode,
				CASE WHEN ?::boolean THEN 1 ELSE NULL END AS frozen_authority_version, NULL::uuid AS target_run_id),
				a AS (SELECT ?::text AS mode)
				SELECT `+matchingCanonicalThresholdDriftPredicate+` FROM h CROSS JOIN a`,
				tt.evidence, tt.mode, tt.frozen, tt.authority, appsettings.MatchingPairThresholdKey,
				strconv.FormatFloat(*appsettings.DefaultRuntimeSettingsExpected().MatchingPairThreshold, 'f', -1, 64)).Scan(ctx, &got)
			if err != nil || got != tt.want {
				t.Fatalf("drift=%v, want %v: %v", got, tt.want, err)
			}
		})
	}
}
