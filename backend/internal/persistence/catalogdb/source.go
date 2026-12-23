package catalogdb

import "github.com/google/uuid"

type Source struct {
	ID                    uuid.UUID `bun:"id,type:uuid"`
	ProviderID            uuid.UUID `bun:"provider_id,type:uuid"`
	Endpoint              string    `bun:"endpoint"`
	ConfigurationIdentity string    `bun:"configuration_identity"`
}
