package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/persistence/catalogdb"
)

type matchingDiagnosticConflict struct {
	reason string
	values []slog.Attr
}

func (e *matchingDiagnosticConflict) Error() string { return ErrIncomingMatchConflict.Error() }
func (e *matchingDiagnosticConflict) Unwrap() error { return ErrIncomingMatchConflict }

func matchConflict(reason string, values ...slog.Attr) error {
	return &matchingDiagnosticConflict{reason: reason, values: values}
}

// LogMatchingRejection records revalidation details without changing API errors
// or exposing the underlying provider payload, local paths, or credentials.
func LogMatchingRejection(ctx context.Context, stage string, cause error, attrs ...slog.Attr) {
	attrs = append(attrs, slog.String("phase", stage))
	var detail *matchingDiagnosticConflict
	switch {
	case errors.As(cause, &detail):
		attrs = append(attrs, slog.String("reason", detail.reason))
		attrs = append(attrs, detail.values...)
	case errors.Is(cause, ErrMatchingManualProtection):
		attrs = append(attrs, slog.String("reason", "manual_protection"))
	case errors.Is(cause, ErrMatchingTargetNeedsRefresh):
		attrs = append(attrs, slog.String("reason", "grouping_pending"))
	default:
		attrs = append(attrs, slog.String("reason", "unclassified_fence"))
	}
	slog.LogAttrs(ctx, slog.LevelWarn, "matching_revalidation_rejected", attrs...)
}

type matchingFieldDiff struct {
	Path          string      `json:"path"`
	Expected      string      `json:"expected_sha256,omitempty"`
	Observed      string      `json:"observed_sha256,omitempty"`
	ExpectedOrder json.Number `json:"expected_fetch_order,omitempty"`
	ObservedOrder json.Number `json:"observed_fetch_order,omitempty"`
}

// matchingJSONDiff identifies the changed leaves. Hashes distinguish different
// values at the same path without turning the log into a metadata dump.
func matchingJSONDiff(before, after []byte) slog.Attr {
	var expected, observed any
	for i, raw := range []struct {
		data []byte
		dest *any
	}{{before, &expected}, {after, &observed}} {
		decoder := json.NewDecoder(bytes.NewReader(raw.data))
		decoder.UseNumber()
		if err := decoder.Decode(raw.dest); err != nil {
			return slog.Group("diff", slog.Int("invalid_input", i))
		}
	}
	var fields []matchingFieldDiff
	var visit func(string, any, any, bool, bool)
	const maxFields = 24
	truncated := false
	visit = func(path string, lhs, rhs any, hasLHS, hasRHS bool) {
		if hasLHS == hasRHS && reflect.DeepEqual(lhs, rhs) {
			return
		}
		if len(fields) >= maxFields {
			truncated = true
			return
		}
		if left, ok := lhs.(map[string]any); ok {
			if right, ok := rhs.(map[string]any); ok {
				keys := make(map[string]any, len(left)+len(right))
				maps.Copy(keys, left)
				maps.Copy(keys, right)
				for _, key := range slices.Sorted(maps.Keys(keys)) {
					l, lok := left[key]
					r, rok := right[key]
					visit(path+"."+key, l, r, lok, rok)
				}
				return
			}
		}
		if left, ok := lhs.([]any); ok {
			if right, ok := rhs.([]any); ok && len(left) == len(right) {
				for i := range left {
					visit(path+"["+strconv.Itoa(i)+"]", left[i], right[i], true, true)
				}
				return
			}
		}
		if len(path) > 256 {
			path = path[:256] + "…"
		}
		field := matchingFieldDiff{Path: path}
		if hasLHS {
			field.Expected = matchingDiagnosticHash(lhs)
		}
		if hasRHS {
			field.Observed = matchingDiagnosticHash(rhs)
		}
		if strings.HasSuffix(path, ".FetchOrder") || strings.HasSuffix(path, ".fetch_order") {
			field.ExpectedOrder, _ = lhs.(json.Number)
			field.ObservedOrder, _ = rhs.(json.Number)
		}
		fields = append(fields, field)
	}
	visit("$", expected, observed, true, true)
	return slog.Group("diff", slog.Any("fields", fields), slog.Bool("truncated", truncated))
}

func matchingDiagnosticHash(value any) string {
	raw, _ := json.Marshal(value)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

func matchingProjectionDiagnostics(expected *ProviderMatchingSnapshot, observed ProviderMatchingSnapshot) []slog.Attr {
	if expected == nil {
		return nil
	}
	oldValues, oldErr := fallbackLayoutProjectionValues(*expected)
	newValues, newErr := fallbackLayoutProjectionValues(observed)
	if oldErr != nil || newErr != nil {
		return []slog.Attr{slog.Bool("normalized_projection_available", false)}
	}
	if !bytes.Equal(oldValues, newValues) {
		return []slog.Attr{slog.Bool("same_normalized_projection", false), matchingJSONDiff(oldValues, newValues)}
	}
	type rawProjection struct {
		Releases              []catalogdb.MatchingRelease
		Entities              []MatchingProjectionEntity
		ResponseRevisions     map[string]*string
		ResponsePayloadHashes map[string]string
	}
	project := func(snapshot ProviderMatchingSnapshot) rawProjection {
		result := rawProjection{Releases: snapshot.Releases, Entities: snapshot.ProjectionEntities,
			ResponseRevisions:     make(map[string]*string, len(snapshot.Responses)),
			ResponsePayloadHashes: make(map[string]string, len(snapshot.Responses))}
		for key, response := range snapshot.Responses {
			if response != nil {
				id := matchingDiagnosticHash(key)
				result.ResponseRevisions[id] = response.Revision
				hash := sha256.Sum256(response.Payload)
				result.ResponsePayloadHashes[id] = hex.EncodeToString(hash[:])
			}
		}
		return result
	}
	before, _ := json.Marshal(project(*expected))
	after, _ := json.Marshal(project(observed))
	return []slog.Attr{slog.Bool("same_normalized_projection", true), matchingJSONDiff(before, after)}
}
