package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/librarymetadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

func TestCurrentAutomaticAlbumUnusableSourcesRequireAllScopedWork(t *testing.T) {
	base, _, _, position, _ := automaticAdmissionFixture(t)
	snapshot := base.snapshot
	snapshot.Sources = snapshot.Sources[:1]
	snapshot.SourceAssociations = snapshot.SourceAssociations[:1]
	snapshot.Sources[0].Selected = false
	snapshot.SourceAssociations[0].Selected = false
	snapshot.SourceAssociations[0].DecisionMethod = "automatic"
	good, bad := snapshot.Sources[0].Input.WorkID, uuid.New()
	snapshot.UnusableAutomaticSourceWorkIDs = []uuid.UUID{bad}
	album := &persistence.PublicationAutoAlbumRequest{Scope: []persistence.PublicationAutoAlbumPosition{{
		PositionID: position, WorkIDs: []uuid.UUID{bad, good},
	}}}
	if _, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, album, position); err != nil {
		t.Fatalf("unusable work hid a selectable unselected alternative: %v", err)
	}
	snapshot.Sources = nil
	if _, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, album, position); !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		t.Fatalf("missing alternative was treated as unusable: %v", err)
	}
	snapshot.UnusableAutomaticSourceWorkIDs = append(snapshot.UnusableAutomaticSourceWorkIDs, good)
	if _, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, album, position); !errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired) {
		t.Fatalf("all exact probes unusable should require review: %v", err)
	}
}

func TestCurrentAutomaticPublicationUsesOnlyExactManualConfirmationSource(t *testing.T) {
	base, _, _, position, _ := automaticAdmissionFixture(t)
	snapshot := base.snapshot
	confirmed := snapshot.Sources[1]
	snapshot.SourceAssociations[0].Selected = false
	snapshot.Sources[0].Selected = false
	request := &persistence.PublicationAutoAlbumRequest{
		ConfirmationID: uuid.New(), ConfirmationKind: persistence.MatchingReceiptKindManual,
		Scope: []persistence.PublicationAutoAlbumPosition{{
			PositionID: position,
			WorkIDs:    []uuid.UUID{confirmed.Selection.WorkID},
			Sources: []persistence.PublicationAutoAlbumSource{{
				WorkID: confirmed.Selection.WorkID, LocationID: confirmed.Selection.LocationID,
				MediaVariantID: confirmed.Selection.MediaVariantID, TrackSourceID: confirmed.AssociationID,
			}},
		}},
	}
	choice, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, request, position)
	if err != nil || choice.MediaVariantID != confirmed.Selection.MediaVariantID {
		t.Fatalf("choose exact confirmed source, not a higher-quality unrelated source: %+v, %v", choice, err)
	}
	snapshot.SourceAssociations[0].Selected = true
	snapshot.SourceAssociations[1].Selected = false
	if _, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, request, position); !errors.Is(err, ErrAutomaticAlbumCurrentManualSourceRequired) {
		t.Fatalf("existing unrelated manual selection was not protected: %v", err)
	}
	snapshot.SourceAssociations[0].Selected = false
	snapshot.Sources[1].Selection.LocationID = uuid.New()
	if _, err := currentAutomaticAlbumSourceChoice(snapshot, publication.AudioFormatMKA, request, position); !errors.Is(err, ErrAutomaticAlbumCurrentSourcePending) {
		t.Fatalf("replaced source location was not rejected: %v", err)
	}
}

type currentAlbumFixture struct {
	*automaticAdmissionServiceRepository
	request         persistence.PublicationAutoAlbumRequest
	dispatched      []uuid.UUID
	coverReady      bool
	redispatched    int
	admissionWrites int
	admissionErr    error
}

func (*currentAlbumFixture) ReadAutomaticAlbumConsumedPositions(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

func (r *currentAlbumFixture) ReadPublicationAutoAlbumDelivery(context.Context, uuid.UUID, uuid.UUID) (*persistence.PublicationAutoAlbumRequest, error) {
	return &r.request, nil
}

func (r *currentAlbumFixture) ReadAutomaticAlbumReadyPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution) (*persistence.AutomaticAlbumReadyPosition, error) {
	return &persistence.AutomaticAlbumReadyPosition{CurrentData: true}, nil
}

func (r *currentAlbumFixture) ReadAutomaticAlbumCurrentCover(context.Context, *persistence.LibraryFirstPublicationContext) (bool, error) {
	return r.coverReady, nil
}

func (r *currentAlbumFixture) DispatchCurrentAutomaticAlbum(_ context.Context, _ persistence.PublicationAutoAlbumRequest, positions []uuid.UUID, _ persistence.RiverInserter) (bool, error) {
	r.dispatched = positions
	return true, nil
}

func (r *currentAlbumFixture) RedispatchCurrentAutomaticAlbumPosition(context.Context, persistence.AutomaticAlbumPositionArgs, persistence.AutomaticAlbumJobExecution, persistence.RiverInserter) error {
	r.redispatched++
	return nil
}

func (r *currentAlbumFixture) AdmitAutomaticAlbumFirstPublication(ctx context.Context, first persistence.FirstPublicationAdmission, _ persistence.RiverInserter) (uuid.UUID, error) {
	r.lastFirst = &first
	if _, err := first.PrepareFirst(ctx, persistence.FirstPublicationAdmissionSnapshot{
		Context: r.authoritative, Settings: r.settings,
		Installations: []persistence.ToolInstallation{*r.installation},
	}, first.PublicationAdmission); err != nil {
		return uuid.Nil, err
	}
	if r.admissionErr != nil {
		return uuid.Nil, r.admissionErr
	}
	r.admissionWrites++
	return uuid.New(), nil
}

func TestCurrentAutomaticAlbumLyricsNeedsProofOfAbsence(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		tags       map[string][]string
		enabled    bool
		wantReview bool
	}{
		{name: "unknown saved metadata is not absence", wantReview: true},
		{name: "conflicting synced lyrics", tags: map[string][]string{"LYRICS": {"[00:01.00] a", "[00:02.00] b"}}, wantReview: true},
		{name: "incomplete exact query", tags: map[string][]string{"TITLE": {"Title"}}, enabled: true, wantReview: true},
		{name: "observed no synced lyrics and provider disabled", tags: map[string][]string{}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			associationID := uuid.New()
			source := persistence.FirstPublicationSource{AssociationID: associationID}
			if scenario.tags != nil {
				source.Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{Tags: scenario.tags}
			}
			snapshot := &persistence.LibraryFirstPublicationContext{
				SourceAssociations: []persistence.PublicationSourceAssociation{{ID: associationID, DecisionMethod: "automatic", Compatible: true}},
			}
			lyrics, lookup, ready, err := currentAutomaticAlbumLyrics(snapshot, &source, scenario.enabled, "synced")
			if scenario.wantReview {
				if ready || lookup != nil || !errors.Is(err, ErrAutomaticAlbumCurrentManualLyricsRequired) {
					t.Fatalf("unknown lyrics state became a fact or a lookup: ready=%t lookup=%v err=%v", ready, lookup, err)
				}
			} else if err != nil || !ready || lookup != nil || lyrics.Source != "none" {
				t.Fatalf("documented absence rule did not resolve: lyrics=%+v ready=%t lookup=%v err=%v", lyrics, ready, lookup, err)
			}
		})
	}
}

func TestCurrentAutomaticAlbumPositionUsesInputsAtStart(t *testing.T) {
	const privateValue = "/private/metadata-not-for-diagnostics"
	for _, scenario := range []struct {
		name        string
		change      func(*currentAlbumFixture)
		wantErr     error
		wantWrites  int
		wantWake    int
		wantReceipt string
		wantReason  string
	}{
		{name: "uses source lyrics changed after dispatch", wantWrites: 1, wantReceipt: "source"},
		{name: "does not report a corrupt namespace as a superseded grant", wantErr: ErrAutomaticAlbumNamespaceUnavailable, change: func(r *currentAlbumFixture) {
			r.authoritative.NamespaceClaims = []persistence.PublicationNamespaceClaim{
				{CanonicalKey: "a", RelativePath: "artist", NodeKind: "dir"},
				{CanonicalKey: "a", RelativePath: "album", NodeKind: "dir"},
			}
		}},
		{name: "replans after a sibling claims a shared directory", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "namespace_changed", change: func(r *currentAlbumFixture) {
			r.admissionErr = fmt.Errorf("%s: %w", privateValue, persistence.ErrPublicationNamespaceChanged)
		}},
		{name: "replans after a source association changes", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "source_association_changed", change: func(r *currentAlbumFixture) {
			r.admissionErr = persistence.ErrAutomaticAlbumCurrentSourceChanged
		}},
		{name: "does not log an unrelated error", wantErr: errPrivateAutomaticAlbumFixture, change: func(r *currentAlbumFixture) {
			r.admissionErr = fmt.Errorf("%s: %w", privateValue, errPrivateAutomaticAlbumFixture)
		}},
		{name: "preserves current manual lyrics", wantWrites: 1, wantReceipt: "manual", change: func(r *currentAlbumFixture) {
			r.snapshot.Metadata.Position.Envelope.Desired = map[string]librarymetadata.FieldValue{
				"synced_lyrics": librarymetadata.ManualFieldValue(librarymetadata.StateValue, "[00:01.00] manual", true),
			}
			r.authoritative.Metadata = r.snapshot.Metadata
		}},
		{name: "ignores a cover revision with the same effective choice", wantWrites: 1, wantReceipt: "source", change: func(r *currentAlbumFixture) {
			r.authoritative.EffectiveCover.Revision++
			r.authoritative.EffectiveCoverInput.Revision++
		}},
		{name: "uses a different current cover selected before position start", wantWrites: 1, wantReceipt: "source", change: func(r *currentAlbumFixture) {
			applyCurrentAlbumTestCover(r.snapshot)
			r.authoritative.EffectiveCover = r.snapshot.EffectiveCover
			r.authoritative.EffectiveCoverInput = r.snapshot.EffectiveCoverInput
		}},
		{name: "rejects a cover selected after position start", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "cover_choice_changed", change: func(r *currentAlbumFixture) {
			applyCurrentAlbumTestCover(r.authoritative)
		}},
		{name: "blocks changed lyrics after start", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "lyrics_receipt_changed", change: func(r *currentAlbumFixture) {
			r.authoritative.Sources[0].Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{
				MetadataResultID: uuid.New(), WinningResultID: uuid.New(), Tags: map[string][]string{"LYRICS": {"[00:01.00] after start"}},
			}
		}},
		{name: "blocks changed path after start", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "path_witness_changed", change: func(r *currentAlbumFixture) {
			r.authoritative.TemplateTokens = map[string]string{"TRACK_NAME": "Retitled"}
			r.authoritative.Tags.Position.Title = "Retitled"
		}},
		{name: "blocks changed edition after start", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "edition_changed", change: func(r *currentAlbumFixture) {
			r.authoritative.ArtworkEditionMBID = uuid.New()
		}},
		{name: "blocks changed frozen input after start", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "frozen_inputs_changed", change: func(r *currentAlbumFixture) {
			r.authoritative.Sources[0].Input.ProbeResultID = uuid.New()
		}},
		{name: "does not replace a newer first publication", wantErr: persistence.ErrAutomaticAlbumPositionSuperseded, change: func(r *currentAlbumFixture) {
			position := *r.authoritative.Library
			position.Current = &persistence.LibraryPublicationCurrent{Record: persistence.TrackPublication{Generation: uuid.New()}}
			r.authoritative.Library = &position
		}},
		{name: "waits for an active attempt rather than completing demand", wantErr: ErrAutomaticAlbumCurrentPositionBusy, change: func(r *currentAlbumFixture) {
			position := *r.snapshot.Library
			position.ActiveAttempt = &persistence.LibraryPublicationOperation{}
			r.snapshot.Library = &position
		}},
		{name: "waits for a competing attempt admitted after start", wantErr: ErrAutomaticAlbumCurrentPositionBusy, change: func(r *currentAlbumFixture) {
			position := *r.authoritative.Library
			position.ActiveAttempt = &persistence.LibraryPublicationOperation{}
			r.authoritative.Library = &position
		}},
		{name: "returns unresolved cover demand to dispatcher", wantWake: 1, change: func(r *currentAlbumFixture) {
			r.coverReady = false
		}},
		{name: "returns changed artwork edition to dispatcher", wantWake: 1, change: func(r *currentAlbumFixture) {
			r.admissionErr = persistence.ErrPublicationAlbumEditionChanged
		}},
		{name: "reports a preview blocker instead of superseding the position", wantErr: ErrAutomaticAlbumAdmissionBlocked, change: func(r *currentAlbumFixture) {
			r.snapshot.Blockers = []string{"publication preview blocked"}
		}},
		{name: "replans if a blocker appears after the initial preview", wantErr: ErrAutomaticAlbumCurrentInputsChanged, wantReason: "preview_became_blocked", change: func(r *currentAlbumFixture) {
			r.authoritative.Blockers = []string{"publication preview blocked"}
		}},
		{name: "keeps demand when the scoped source disappears after dispatch", wantErr: ErrAutomaticAlbumCurrentSourcePending, change: func(r *currentAlbumFixture) {
			r.snapshot.Sources = nil
			r.coverReady = false // A simultaneous asset change cannot mask the source outcome.
		}},
		{name: "selects an eligible scoped automatic source when nothing is selected", wantWrites: 1, wantReceipt: "source", change: func(r *currentAlbumFixture) {
			r.snapshot.Sources[0].Selected = false
			r.snapshot.SourceAssociations[0].Selected = false
			r.authoritative.Sources[0].Selected = false
		}},
		{name: "returns a manual source choice to dispatcher for review", wantWake: 1, change: func(r *currentAlbumFixture) {
			r.snapshot.SourceAssociations[0].DecisionMethod = "manual"
		}},
		{name: "returns a source needing stream selection to dispatcher for review", wantWake: 1, change: func(r *currentAlbumFixture) {
			r.snapshot.Sources[0].AudioStreamCount = 2
			r.snapshot.Sources[0].RequiresExplicitStreamSelection = true
		}},
		{name: "returns unknown lyrics to dispatcher for review", wantWake: 1, change: func(r *currentAlbumFixture) {
			r.snapshot.Sources[0].Input.AnalysedMetadata = nil
		}},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			base, runtime, release, position, guard := automaticAdmissionFixture(t)
			snapshot := base.snapshot
			snapshot.Sources = snapshot.Sources[:1]
			snapshot.SourceAssociations = snapshot.SourceAssociations[:1]
			snapshot.SourceAssociations[0].DecisionMethod = "automatic"
			snapshot.EffectiveCover = persistence.EffectiveReleaseCoverSummary{Revision: 1, Mode: "automatic", State: "absent"}
			snapshot.EffectiveCoverInput = persistence.PublicationAttemptCoverInput{ReleaseID: release, Revision: 1, Mode: "automatic", State: "absent"}
			initial := &persistence.PublicationAnalysedMetadata{
				MetadataResultID: uuid.New(), WinningResultID: uuid.New(), Tags: map[string][]string{"LYRICS": {"[00:01.00] at dispatch"}},
			}
			snapshot.Sources[0].Input.AnalysedMetadata = initial
			base.settings[settings.LRCLIBEnabledKey] = "false"
			r := &currentAlbumFixture{automaticAdmissionServiceRepository: base, coverReady: true, request: persistence.PublicationAutoAlbumRequest{
				ApplyOperationID: uuid.New(), Delivery: uuid.New(), ReleaseID: release, OutputEpoch: guard.OutputEpoch,
				Scope: []persistence.PublicationAutoAlbumPosition{{PositionID: position, WorkIDs: []uuid.UUID{snapshot.Sources[0].Input.WorkID}}},
			}}
			artwork := &artworkPreparationFixture{err: errors.New("provider artwork must not be called")}
			service := newLibraryPublications(r, runtime, libraryPublicationsTestRiver{}, tools.Platform{GOOS: "darwin", GOARCH: "arm64"}).
				WithPublicationArtwork(artwork)
			if err := service.AdmitAutomaticAlbum(t.Context(), r.request); !errors.Is(err, ErrAutomaticAlbumPrerequisitesPending) ||
				len(r.dispatched) != 1 || r.dispatched[0] != position || r.admissionWrites != 0 {
				t.Fatalf("dispatch = %v, positions=%v, writes=%d", err, r.dispatched, r.admissionWrites)
			}
			snapshot.Sources[0].Input.AnalysedMetadata = &persistence.PublicationAnalysedMetadata{
				MetadataResultID: uuid.New(), WinningResultID: uuid.New(), Tags: map[string][]string{"LYRICS": {"[00:01.00] at position start"}},
			}
			authoritative := *snapshot
			authoritative.Sources = append([]persistence.FirstPublicationSource(nil), snapshot.Sources...)
			r.authoritative = &authoritative
			if scenario.change != nil {
				scenario.change(r)
			}
			args := persistence.AutomaticAlbumPositionArgs{ApplyOperationID: r.request.ApplyOperationID, Delivery: r.request.Delivery, PositionID: position}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			err := service.AdmitAutomaticAlbumPosition(t.Context(), args, persistence.AutomaticAlbumJobExecution{ID: 1, Attempt: 1})
			if !errors.Is(err, scenario.wantErr) || r.admissionWrites != scenario.wantWrites || r.redispatched != scenario.wantWake || artwork.calls != 0 {
				t.Fatalf("position err=%v writes=%d wakes=%d provider calls=%d", err, r.admissionWrites, r.redispatched, artwork.calls)
			}
			if scenario.wantReason == "" {
				if logs.Len() != 0 {
					t.Fatal("unexpected admission conflict log")
				}
			} else {
				var record map[string]any
				if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
					t.Fatalf("expected one structured conflict log: %v", err)
				}
				if record["reason"] != scenario.wantReason || record["job_kind"] != args.Kind() ||
					record["river_job_id"] != float64(1) || record["river_attempt"] != float64(1) {
					t.Fatalf("wrong conflict diagnostic: %v", record)
				}
				if bytes.Contains(logs.Bytes(), []byte(privateValue)) {
					t.Fatal("admission diagnostic exposed private data")
				}
			}
			if scenario.wantReceipt != "" {
				if r.lastFirst.NamespaceManifest != nil || r.lastFirst.AutomaticAlbumPosition.Namespace == nil {
					t.Fatal("automatic FIRST must bind the rendered target, not a preliminary native manifest")
				}
				receipt := r.lastFirst.AutomaticAlbumPosition
				wantText := "[00:01.00] at position start"
				if scenario.wantReceipt == "manual" {
					wantText = "[00:01.00] manual"
				}
				if !receipt.CurrentData || receipt.Lyrics.Source != scenario.wantReceipt || receipt.Lyrics.Lyrics != wantText {
					t.Fatalf("admission used the wrong lyrics: %+v", receipt)
				}
			}
		})
	}
}

var errPrivateAutomaticAlbumFixture = errors.New("unclassified admission failure")

func applyCurrentAlbumTestCover(snapshot *persistence.LibraryFirstPublicationContext) {
	generation := uuid.New()
	snapshot.EffectiveCover.State, snapshot.EffectiveCover.Generation = "value", &generation
	snapshot.EffectiveCoverInput.State, snapshot.EffectiveCoverInput.Generation = "value", &generation
	data := []byte{1, 2, 3}
	mime, size, digest := "image/png", int64(len(data)), sha256.Sum256(data)
	snapshot.EffectiveCoverInput.Bytes = data
	snapshot.EffectiveCoverInput.MIME = &mime
	snapshot.EffectiveCoverInput.Size = &size
	snapshot.EffectiveCoverInput.SHA256 = digest[:]
	snapshot.EffectiveCoverInput.Derivative.State = persistence.PublicationCoverDerivativeReady
	snapshot.EffectiveCoverInput.Derivative.SHA256 = digest[:]
	snapshot.EffectiveCoverInput.Derivative.Bytes = data
	snapshot.EffectiveCoverInput.Derivative.Size = size
	snapshot.EffectiveCoverInput.TransformVersion = persistence.PublicationCoverTransformVersion
}
