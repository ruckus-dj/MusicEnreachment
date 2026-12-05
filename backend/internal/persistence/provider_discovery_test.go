package persistence

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestApplySuccessfulDiscoveryRejectsNonDiscoveryAndReservedTickets(t *testing.T) {
	base := ProviderSuccessfulResponse{
		Ticket: ProviderRefreshTicket{
			ProviderSourceID: uuid.New(), ProviderID: uuid.New(),
			ConfigurationIdentity: "config", CacheKey: "artist-search:0:25:example",
		},
		FetchedAt: time.Now(), Payload: []byte(`{"artists":[]}`),
	}
	tests := []struct {
		name   string
		change func(*ProviderSuccessfulResponse)
	}{
		{"lookup key", func(r *ProviderSuccessfulResponse) { r.Ticket.CacheKey = "artist-lookup:example" }},
		{"reserved generation", func(r *ProviderSuccessfulResponse) { r.Ticket.Generation = 1 }},
		{"reserved fetch order", func(r *ProviderSuccessfulResponse) { r.Ticket.FetchOrder = 1 }},
		{"non-object payload", func(r *ProviderSuccessfulResponse) { r.Payload = []byte(`[]`) }},
		{"complete graph", func(r *ProviderSuccessfulResponse) { r.Graph.Complete = true }},
	}
	repository := &ProviderCacheRepository{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := base
			tt.change(&response)
			if err := repository.ApplySuccessfulDiscovery(context.Background(), response); err == nil {
				t.Fatal("expected invalid discovery to be rejected before accessing the database")
			}
		})
	}
}
