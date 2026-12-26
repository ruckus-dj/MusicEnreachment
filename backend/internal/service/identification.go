package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/acoustid"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// FingerprintProvider reads accepted evidence or admits a durable request.
// Identify must never wait for transport or for another job. Terminal
// provider failures are results. Errors abort admission on stale inputs,
// cancellation or storage failures.
type FingerprintProvider interface {
	domain.Provider
	SourceID() uuid.UUID
	Identify(context.Context, IdentificationVariant) (domain.IdentificationResult, error)
}

type IdentificationVariant struct {
	domain.MediaVariant
	workID   uuid.UUID
	Previous domain.IdentificationResult
}

type identificationRepository interface {
	WithIdentificationGroup(context.Context, []domain.IdentificationFile, func(*persistence.IdentificationGroup, []persistence.IncomingGroupingCapture) error) error
}

// IdentifyGroup accepts the last results on re-entry.
// Any pending result defers the entire group before catalog retrieval.
func (s *ProviderFetchService) IdentifyGroup(ctx context.Context, files []domain.IdentificationFile, previous []domain.IdentificationResult, additional ...FingerprintProvider) ([]domain.IdentificationResult, error) {
	return s.identifyGroup(ctx, files, previous, nil, additional...)
}

func (s *ProviderFetchService) identifyGroup(ctx context.Context, files []domain.IdentificationFile, previous []domain.IdentificationResult, wait *persistence.IdentificationWait, additional ...FingerprintProvider) ([]domain.IdentificationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.operations == nil {
		return nil, errors.New("identification repository unavailable")
	}
	if len(files) == 0 {
		return nil, persistence.ErrSourceAnalysisStale
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if strings.TrimSpace(f.FileID) == "" || seen[f.FileID] || f.WorkID == uuid.Nil {
			return nil, persistence.ErrSourceAnalysisStale
		}
		seen[f.FileID] = true
	}
	var results []domain.IdentificationResult
	err := s.operations.WithIdentificationGroup(ctx, files, func(group *persistence.IdentificationGroup, captures []persistence.IncomingGroupingCapture) error {
		if !matchingGroupAudioReady(captures) {
			return persistence.ErrSourceAnalysisStale
		}
		keys := make(map[domain.MediaVariantID]string, len(files))
		ordered := make([]string, 0, len(files))
		for _, c := range captures {
			if c.VariantID == nil || c.ProbeWinner == nil || c.FingerprintDuration == nil {
				return persistence.ErrSourceAnalysisStale
			}
			if _, valid := acoustid.LookupDuration(*c.FingerprintDuration); !valid {
				return persistence.ErrSourceAnalysisStale
			}
			key, err := persistence.AcoustIDRequestCacheKeyForCapture(c)
			if err != nil || keys[*c.VariantID] != "" && keys[*c.VariantID] != key {
				return persistence.ErrSourceAnalysisStale
			}
			keys[*c.VariantID] = key
			ordered = append(ordered, key)
		}
		source, err := group.LockAcoustID(ctx, ordered)
		if err != nil {
			return err
		}
		provider := acoustIDIdentifier{useAccepted: wait != nil, group: group, client: s.river, source: source, keys: keys}
		if wait != nil {
			previous, err = group.Resume(ctx, *wait, keys, source)
			if err != nil {
				return err
			}
		}
		results, err = identifyVariants(ctx, files, captures, previous, append([]FingerprintProvider{provider}, additional...)...)
		if err == nil && wait != nil {
			return group.SaveWait(ctx, *wait, previous, results)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

func identifyVariants(ctx context.Context, files []domain.IdentificationFile, captures []persistence.IncomingGroupingCapture, previous []domain.IdentificationResult, providers ...FingerprintProvider) ([]domain.IdentificationResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(files) != len(captures) {
		return nil, persistence.ErrSourceAnalysisStale
	}
	for i, c := range captures {
		if c.WorkID != files[i].WorkID || c.VariantID == nil || *c.VariantID != files[i].VariantID {
			return nil, persistence.ErrSourceAnalysisStale
		}
	}
	type request struct {
		variant domain.MediaVariantID
		source  uuid.UUID
		code    string
	}
	prior := make(map[request]domain.IdentificationResult, len(previous))
	for _, r := range previous {
		prior[request{r.VariantID, r.ProviderSourceID, r.Code}] = r
	}
	resolved := make(map[request]domain.IdentificationResult)
	results := make([]domain.IdentificationResult, 0, len(files)*len(providers))
	for i, file := range files {
		for _, provider := range providers {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			key := request{file.VariantID, provider.SourceID(), provider.Code()}
			result, ok := resolved[key]
			if !ok {
				media := captures[i].Variant()
				if media == nil {
					return nil, persistence.ErrSourceAnalysisStale
				}
				variant := IdentificationVariant{MediaVariant: *media, workID: file.WorkID, Previous: prior[key]}
				var err error
				result, err = provider.Identify(ctx, variant)
				if err != nil {
					return nil, err
				}
				result.VariantID, result.ProviderSourceID, result.Code = key.variant, key.source, key.code
				resolved[key] = result
				delete(prior, key)
			}
			result.FileID = file.FileID
			results = append(results, result)
		}
	}
	// A missing provider or changed variant cannot silently discard a
	// pending member of this continuation.
	if len(prior) > 0 {
		return nil, persistence.ErrSourceAnalysisStale
	}
	return results, nil
}

type acoustIDIdentifier struct {
	useAccepted bool
	group       *persistence.IdentificationGroup
	client      persistence.RiverInserter
	source      uuid.UUID
	keys        map[domain.MediaVariantID]string
}

func (acoustIDIdentifier) Name() string          { return "AcoustID" }
func (p acoustIDIdentifier) Code() string        { return "acoustid" }
func (p acoustIDIdentifier) SourceID() uuid.UUID { return p.source }

func (p acoustIDIdentifier) Identify(ctx context.Context, variant IdentificationVariant) (domain.IdentificationResult, error) {
	key := p.keys[variant.ID]
	var previous uuid.UUID
	if variant.Previous.CacheKey == key {
		// A settled member of this trial is independent of later refreshes
		// while its siblings await delivery.
		switch variant.Previous.State {
		case domain.IdentificationReady, domain.IdentificationFailed, domain.IdentificationCancelled, domain.IdentificationSkipped:
			return variant.Previous, nil
		}
		previous = variant.Previous.OperationID
	}
	lookup, err := p.group.IdentifyAcoustID(ctx, variant.workID, previous, key, p.client, acoustIDFetchInsertOpts(),
		acoustIDOperationBuilder(false), p.useAccepted)
	if err != nil {
		return domain.IdentificationResult{}, err
	}
	result := domain.IdentificationResult{CacheKey: key, State: lookup.State, OperationID: lookup.OperationID}
	if lookup.State == domain.IdentificationReady {
		var response acoustid.LookupResult
		if json.Unmarshal(lookup.Payload, &response) != nil || !response.Available {
			result.State = domain.IdentificationFailed
		} else {
			result.Candidates = acoustIDCandidates(response)
		}
	}
	return result, nil
}

func acoustIDCandidates(result acoustid.LookupResult) []domain.IdentificationCandidate {
	ids := func(values []string) []domain.ExternalID {
		var out []domain.ExternalID
		for _, value := range values {
			out = append(out, domain.ExternalID{Namespace: "musicbrainz", ID: value})
		}
		return out
	}
	var candidates []domain.IdentificationCandidate
	if !result.Available {
		return nil
	}
	for _, match := range result.Matches {
		recordings, releases := ids(match.RecordingIDs), ids(match.ReleaseIDs)
		if len(recordings)+len(releases) > 0 {
			candidates = append(candidates, domain.IdentificationCandidate{RecordingIDs: recordings, ReleaseIDs: releases, Score: match.Score})
		}
	}
	return candidates
}
