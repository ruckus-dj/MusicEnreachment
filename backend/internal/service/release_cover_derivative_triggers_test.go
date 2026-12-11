package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"github.com/ruckus/MusicEnreachment/backend/internal/settings"
)

type publicationCoverDerivativeTriggerFixture struct {
	calls    [][]byte
	err      error
	onEnsure func()
}

func (fixture *publicationCoverDerivativeTriggerFixture) Ensure(_ context.Context, data []byte) error {
	fixture.calls = append(fixture.calls, bytes.Clone(data))
	if fixture.onEnsure != nil {
		fixture.onEnsure()
	}
	return fixture.err
}

type automaticCoverAcquisitionFixture struct {
	cover        persistence.ReleaseCover
	candidates   *persistence.ReleaseCoverCandidates
	recordCalls  int
	recordedData []byte
}

func (fixture *automaticCoverAcquisitionFixture) ReadReleaseCover(context.Context, uuid.UUID) (persistence.ReleaseCover, error) {
	return fixture.cover, nil
}

func (fixture *automaticCoverAcquisitionFixture) ReadReleaseCoverCandidates(context.Context, uuid.UUID) (*persistence.ReleaseCoverCandidates, error) {
	return fixture.candidates, nil
}

func (fixture *automaticCoverAcquisitionFixture) RecordAutomaticReleaseCoverSelection(_ context.Context, _ uuid.UUID, _ int64, data []byte, mime string, warning *string) (persistence.ReleaseCover, error) {
	fixture.recordCalls++
	fixture.recordedData = bytes.Clone(data)
	fixture.cover.Warning = warning
	if len(data) > 0 {
		generation := uuid.New()
		size := int64(len(data))
		digest := sha256.Sum256(data)
		fixture.cover.SelectedGeneration = &generation
		fixture.cover.SelectedBytes = bytes.Clone(data)
		fixture.cover.SelectedMIME = &mime
		fixture.cover.SelectedSHA256 = digest[:]
		fixture.cover.SelectedSize = &size
	}
	return fixture.cover, nil
}

type releaseCoverSettingsFixture struct{}

func (releaseCoverSettingsFixture) ReadRuntimeSettings(context.Context) (settings.RuntimeSettings, error) {
	return settings.RuntimeSettings{}, nil
}

type releaseCoverInstallationsFixture struct{}

func (releaseCoverInstallationsFixture) GetInstallation(context.Context, uuid.UUID) (*persistence.ToolInstallation, error) {
	return &persistence.ToolInstallation{}, nil
}

type releaseCoverAdmissionFixture struct{}

func (releaseCoverAdmissionFixture) AdmitReleaseCoverApply(context.Context, persistence.ReleaseCoverApplyAdmission, persistence.RiverInserter) (persistence.ReleaseCoverBatchAdmission, error) {
	return persistence.ReleaseCoverBatchAdmission{}, nil
}

func (releaseCoverAdmissionFixture) AdmitReleaseCoverRetry(context.Context, persistence.ReleaseCoverRetryAdmission, persistence.RiverInserter) (persistence.ReleaseCoverBatchAdmission, error) {
	return persistence.ReleaseCoverBatchAdmission{}, nil
}

func TestReleaseCoverSavePreparesDerivativeBeforeAuthorityCAS(t *testing.T) {
	releaseID := uuid.New()
	fixture := &releaseCoverRepositoryFixture{cover: persistence.ReleaseCover{ReleaseID: releaseID, Revision: 3, Mode: "automatic"}}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	derivatives.onEnsure = func() {
		if fixture.setCalls != 0 {
			t.Fatal("derivative preparation ran after the authority CAS")
		}
	}
	data := releaseCoverPNG(t)
	saved, err := NewReleaseCovers(fixture).WithPublicationCoverDerivatives(derivatives).
		Save(context.Background(), releaseID, 3, data, "image/png")
	if err != nil {
		t.Fatal(err)
	}
	if fixture.setCalls != 1 || saved.PendingGeneration == nil {
		t.Fatalf("save = %+v, set calls = %d", saved, fixture.setCalls)
	}
	if len(derivatives.calls) != 1 || !bytes.Equal(derivatives.calls[0], data) {
		t.Fatalf("derivative calls = %d, want the exact original", len(derivatives.calls))
	}
}

func TestReleaseCoverSaveStaleRevisionSkipsDerivative(t *testing.T) {
	releaseID := uuid.New()
	fixture := &releaseCoverRepositoryFixture{cover: persistence.ReleaseCover{ReleaseID: releaseID, Revision: 3, Mode: "automatic"}}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	_, err := NewReleaseCovers(fixture).WithPublicationCoverDerivatives(derivatives).
		Save(context.Background(), releaseID, 2, releaseCoverPNG(t), "image/png")
	if !IsLibraryReleaseCoverConflict(err) {
		t.Fatalf("stale save error = %v, want conflict", err)
	}
	if len(derivatives.calls) != 0 || fixture.setCalls != 0 {
		t.Fatalf("stale save prepared/wrote: calls=%d writes=%d", len(derivatives.calls), fixture.setCalls)
	}
}

func TestReleaseCoverSaveTransientDerivativeFailureDoesNotWrite(t *testing.T) {
	releaseID := uuid.New()
	fixture := &releaseCoverRepositoryFixture{cover: persistence.ReleaseCover{ReleaseID: releaseID, Revision: 3, Mode: "automatic"}}
	derivatives := &publicationCoverDerivativeTriggerFixture{err: errors.New("cache unavailable")}
	_, err := NewReleaseCovers(fixture).WithPublicationCoverDerivatives(derivatives).
		Save(context.Background(), releaseID, 3, releaseCoverPNG(t), "image/png")
	if err == nil {
		t.Fatal("save hid a transient derivative failure")
	}
	if fixture.setCalls != 0 {
		t.Fatal("save wrote pending cover without a durable derivative")
	}
}

func TestReleaseCoverAcquisitionPreparesBeforeAutomaticSelectionCAS(t *testing.T) {
	releaseID := uuid.New()
	data := releaseCoverPNG(t)
	fixture := &automaticCoverAcquisitionFixture{
		cover: persistence.ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"},
		candidates: &persistence.ReleaseCoverCandidates{Candidates: []persistence.ReleaseCoverCandidate{{
			ID: uuid.New(), MIME: "image/png", Data: data, SizeBytes: int64(len(data)),
		}}},
	}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	derivatives.onEnsure = func() {
		if fixture.recordCalls != 0 || fixture.cover.SelectedGeneration != nil {
			t.Fatal("automatic derivative preparation ran after the selection CAS")
		}
	}
	acquisition := NewReleaseCoverAcquisition(fixture, NewReleaseCoverResolver(fixture, nil)).
		WithPublicationCoverDerivatives(derivatives)
	if err := acquisition.Ensure(context.Background(), releaseID); err != nil {
		t.Fatal(err)
	}
	if fixture.recordCalls != 1 || !bytes.Equal(fixture.recordedData, data) {
		t.Fatalf("automatic selection calls=%d data match=%t", fixture.recordCalls, bytes.Equal(fixture.recordedData, data))
	}
	if len(derivatives.calls) != 1 || !bytes.Equal(derivatives.calls[0], data) {
		t.Fatalf("derivative calls = %d, want the resolved original", len(derivatives.calls))
	}
}

func TestReleaseCoverAcquisitionExistingSelectedDoesNotRerunAutomaticSelection(t *testing.T) {
	releaseID, generation := uuid.New(), uuid.New()
	data := releaseCoverPNG(t)
	fixture := &automaticCoverAcquisitionFixture{
		cover: persistence.ReleaseCover{
			ReleaseID: releaseID, Revision: 2, Mode: "automatic",
			SelectedGeneration: &generation, SelectedBytes: data,
		},
	}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	acquisition := NewReleaseCoverAcquisition(fixture, NewReleaseCoverResolver(fixture, nil)).
		WithPublicationCoverDerivatives(derivatives)
	if err := acquisition.Ensure(context.Background(), releaseID); err != nil {
		t.Fatal(err)
	}
	if len(derivatives.calls) != 0 || fixture.recordCalls != 0 {
		t.Fatalf("existing selection reran acquisition or preparation: derivatives=%d records=%d", len(derivatives.calls), fixture.recordCalls)
	}
}

func TestReleaseCoverAcquisitionCannotChangeSelectionDuringInstallation(t *testing.T) {
	coordinator := publication.NewCoordinator()
	releaseID := uuid.New()
	unlock, err := coordinator.Acquire(t.Context(), []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	data := releaseCoverPNG(t)
	fixture := &automaticCoverAcquisitionFixture{
		cover: persistence.ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"},
		candidates: &persistence.ReleaseCoverCandidates{Candidates: []persistence.ReleaseCoverCandidate{{
			ID: uuid.New(), MIME: "image/png", Data: data, SizeBytes: int64(len(data)),
		}}},
	}
	prepared := make(chan struct{})
	derivatives := &publicationCoverDerivativeTriggerFixture{onEnsure: func() { close(prepared) }}
	acquisition := NewReleaseCoverAcquisition(fixture, NewReleaseCoverResolver(fixture, nil)).
		WithPublicationCoverDerivatives(derivatives)
	acquisition.coordinator = coordinator
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- acquisition.Ensure(ctx, releaseID) }()
	select {
	case <-prepared:
	case err := <-done:
		t.Fatalf("acquisition returned before preparation: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("automatic selection did not wait for installation: %v", err)
	}
	if fixture.recordCalls != 0 {
		t.Fatal("automatic selection changed authority while installation owned the fence")
	}
}

func TestReleaseCoverAcquisitionCannotBumpRevisionDuringInstallation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		coordinator := publication.NewCoordinator()
		unlock, err := coordinator.Acquire(t.Context(), []publication.ResourceLock{{Key: GlobalPublicationMutationResource, Mode: publication.Exclusive}})
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()

		releaseID := uuid.New()
		fixture := &automaticCoverAcquisitionFixture{
			cover:      persistence.ReleaseCover{ReleaseID: releaseID, Revision: 1, Mode: "automatic"},
			candidates: &persistence.ReleaseCoverCandidates{},
		}
		acquisition := NewReleaseCoverAcquisition(fixture, NewReleaseCoverResolver(fixture, nil))
		acquisition.coordinator = coordinator
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- acquisition.Ensure(ctx, releaseID) }()
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("warning-only acquisition did not wait for installation: %v", err)
		}
		if fixture.recordCalls != 0 {
			t.Fatal("warning-only acquisition changed authority while installation owned the fence")
		}
	})
}

func TestReleaseCoverAdmissionDerivativeUsesExpectedImage(t *testing.T) {
	releaseID := uuid.New()
	pendingGeneration, selectedGeneration := uuid.New(), uuid.New()
	pending, selected := releaseCoverPNG(t), releaseCoverPNG(t)
	tests := []struct {
		name    string
		cover   persistence.ReleaseCover
		request ReleaseCoverApplyRequest
		retry   bool
		want    []byte
		wantErr error
	}{
		{
			name: "apply prepares the expected pending image",
			cover: persistence.ReleaseCover{
				ReleaseID: releaseID, Revision: 4, Mode: "manual",
				PendingGeneration: &pendingGeneration, PendingBytes: pending,
			},
			request: ReleaseCoverApplyRequest{ExpectedRevision: 4, ExpectedPendingGeneration: pendingGeneration},
			want:    pending,
		},
		{
			name: "retry prepares the expected selected image",
			cover: persistence.ReleaseCover{
				ReleaseID: releaseID, Revision: 5, Mode: "manual",
				SelectedGeneration: &selectedGeneration, SelectedBytes: selected,
			},
			request: ReleaseCoverApplyRequest{ExpectedRevision: 5, ExpectedSelectedGeneration: selectedGeneration},
			retry:   true,
			want:    selected,
		},
		{
			name: "stale revision prepares nothing",
			cover: persistence.ReleaseCover{
				ReleaseID: releaseID, Revision: 4, Mode: "manual",
				PendingGeneration: &pendingGeneration, PendingBytes: pending,
			},
			request: ReleaseCoverApplyRequest{ExpectedRevision: 3, ExpectedPendingGeneration: pendingGeneration},
			wantErr: ErrReleaseCoverConflict,
		},
		{
			name: "stale generation prepares nothing",
			cover: persistence.ReleaseCover{
				ReleaseID: releaseID, Revision: 4, Mode: "manual",
				PendingGeneration: &pendingGeneration, PendingBytes: pending,
			},
			request: ReleaseCoverApplyRequest{ExpectedRevision: 4, ExpectedPendingGeneration: uuid.New()},
			wantErr: ErrReleaseCoverConflict,
		},
		{
			name: "missing pending bytes prepare nothing",
			cover: persistence.ReleaseCover{
				ReleaseID: releaseID, Revision: 4, Mode: "manual",
				PendingGeneration: &pendingGeneration,
			},
			request: ReleaseCoverApplyRequest{ExpectedRevision: 4, ExpectedPendingGeneration: pendingGeneration},
			wantErr: ErrReleaseCoverConflict,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := &releaseCoverRepositoryFixture{cover: test.cover}
			derivatives := &publicationCoverDerivativeTriggerFixture{}
			service := NewReleaseCovers(fixture).WithPublicationCoverDerivatives(derivatives)
			err := service.ensureAdmissionDerivative(context.Background(), releaseID, test.request, test.retry)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("error = %v, want %v", err, test.wantErr)
				}
				if len(derivatives.calls) != 0 {
					t.Fatalf("stale admission prepared %d images", len(derivatives.calls))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(derivatives.calls) != 1 || !bytes.Equal(derivatives.calls[0], test.want) {
				t.Fatalf("derivative calls = %d, want the exact expected image", len(derivatives.calls))
			}
		})
	}
}

func TestReleaseCoverApplyPreparesBeforePublicationLock(t *testing.T) {
	releaseID, generation := uuid.New(), uuid.New()
	data := releaseCoverPNG(t)
	fixture := &releaseCoverRepositoryFixture{cover: persistence.ReleaseCover{
		ReleaseID: releaseID, Revision: 4, Mode: "manual",
		PendingGeneration: &generation, PendingBytes: data,
	}}
	derivatives := &publicationCoverDerivativeTriggerFixture{}
	service := NewReleaseCovers(fixture).
		WithPublicationCoordinator(publication.NewCoordinator()).
		WithPublicationAdmission(releaseCoverSettingsFixture{}, releaseCoverInstallationsFixture{}, releaseCoverAdmissionFixture{}, noOpRiverInserter{}, tools.Platform{}).
		WithPublicationCoverDerivatives(derivatives)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := service.Apply(ctx, releaseID, ReleaseCoverApplyRequest{
		ExpectedEpoch: uuid.New(), ExpectedRevision: 4, ExpectedPendingGeneration: generation,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled apply error = %v, want context cancellation", err)
	}
	if len(derivatives.calls) != 1 {
		t.Fatalf("derivative calls = %d, want preparation before the lock wait", len(derivatives.calls))
	}
}
