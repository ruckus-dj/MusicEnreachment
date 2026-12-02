package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type manualDiscographyFixture struct {
	complete    bool
	completeErr error
	operation   *persistence.Operation
	startErr    error
	startCalls  int
	ensureCalls int
}

func (fixture *manualDiscographyFixture) EnsureArtistDiscography(context.Context, string) error {
	fixture.ensureCalls++
	return nil
}

func (fixture *manualDiscographyFixture) ArtistDiscographyComplete(context.Context, string) (bool, error) {
	return fixture.complete, fixture.completeErr
}

func (fixture *manualDiscographyFixture) StartArtistDiscographyOperation(context.Context, string) (*persistence.Operation, error) {
	fixture.startCalls++
	return fixture.operation, fixture.startErr
}

type manualDiscographyWithoutStarterFixture struct{ complete bool }

func (*manualDiscographyWithoutStarterFixture) EnsureArtistDiscography(context.Context, string) error {
	return nil
}

func (fixture *manualDiscographyWithoutStarterFixture) ArtistDiscographyComplete(context.Context, string) (bool, error) {
	return fixture.complete, nil
}

func TestStartManualDiscographyUsesCompleteCacheWithoutProviderWork(t *testing.T) {
	fixture := &manualDiscographyFixture{complete: true}
	service := newLibraryPublications(nil, nil, nil, tools.Platform{})
	service.WithArtistDiscography(fixture)
	if err := service.startManualDiscography(context.Background(), uuid.NewString()); err != nil {
		t.Fatalf("complete discography error = %v, want nil", err)
	}
	if fixture.startCalls != 0 || fixture.ensureCalls != 0 {
		t.Fatalf("complete discography provider work = start %d, ensure %d; want none", fixture.startCalls, fixture.ensureCalls)
	}
}

func TestStartManualDiscographyReturnsPendingOperationWithoutInlineFetch(t *testing.T) {
	artistMBID := uuid.NewString()
	operationID := uuid.New()
	fixture := &manualDiscographyFixture{operation: &persistence.Operation{ID: operationID}}
	service := newLibraryPublications(nil, nil, nil, tools.Platform{})
	service.WithArtistDiscography(fixture)
	err := service.startManualDiscography(context.Background(), artistMBID)
	var pending *PublicationDiscographyPendingError
	if !errors.As(err, &pending) {
		t.Fatalf("incomplete discography error = %v, want %T", err, pending)
	}
	if pending.OperationID != operationID || pending.ArtistMBID != artistMBID {
		t.Fatalf("pending operation = %#v, want operation %s for artist %s", pending, operationID, artistMBID)
	}
	if !errors.Is(err, ErrPublicationArtistDiscography) {
		t.Fatalf("pending error = %v, want the discography error family", err)
	}
	if fixture.startCalls != 1 || fixture.ensureCalls != 0 {
		t.Fatalf("incomplete discography provider work = start %d, ensure %d; want one background start and no inline fetch", fixture.startCalls, fixture.ensureCalls)
	}
}

func TestStartManualDiscographyClassifiesUnavailableStarter(t *testing.T) {
	service := newLibraryPublications(nil, nil, nil, tools.Platform{})
	service.WithArtistDiscography(&manualDiscographyWithoutStarterFixture{})
	err := service.startManualDiscography(context.Background(), uuid.NewString())
	if !errors.Is(err, ErrPublicationArtistDiscography) {
		t.Fatalf("missing starter error = %v, want the discography error family", err)
	}
	var pending *PublicationDiscographyPendingError
	if errors.As(err, &pending) {
		t.Fatalf("missing starter error = %v, want no pending operation", err)
	}
}

func TestStartManualDiscographyKeepsReadinessFailuresExplicit(t *testing.T) {
	cause := errors.New("provider configuration changed")
	service := newLibraryPublications(nil, nil, nil, tools.Platform{})
	service.WithArtistDiscography(&manualDiscographyFixture{completeErr: cause})
	err := service.startManualDiscography(context.Background(), uuid.NewString())
	if !errors.Is(err, ErrPublicationArtistDiscography) || !errors.Is(err, cause) {
		t.Fatalf("readiness error = %v, want discography failure wrapping %v", err, cause)
	}
}
