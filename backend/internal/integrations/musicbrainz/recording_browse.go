package musicbrainz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	mb "go.uploadedlobster.com/musicbrainzws2"
)

// RecordingBrowseLimit is the requested page size. WS2 may return fewer items.
const RecordingBrowseLimit = mb.MaxLimit

// BrowsedRecording preserves one whole top-level item and its zero-based page coordinates.
type BrowsedRecording struct {
	Raw       json.RawMessage
	ReleaseID string
	Offset    int
	Index     int
	Count     int
	source    string
	seal      string
}

// Matches binds the unmodified selection to the governed provider and request.
func (item BrowsedRecording) Matches(endpoint, id string) bool {
	return item.source != "" && item.source == endpoint && item.seal == item.identity() &&
		ValidateBrowsedRecording(id, item.Raw)
}

func (item BrowsedRecording) identity() string {
	return fmt.Sprintf("%s/%d/%d/%d/%s", item.ReleaseID, item.Offset, item.Index, item.Count, item.Raw)
}

// MatchesProjection allows the same set ordering as duplicate comparison.
// Neither the identity nor the release list belongs in the projected fields.
func (item BrowsedRecording) MatchesProjection(fields json.RawMessage, title string) bool {
	source := recordingForComparison(item.Raw, "")
	projected := recordingForComparison(fields, "")
	if source.body == nil || projected.body == nil || source.body["title"] != title {
		return false
	}
	delete(source.body, "id")
	delete(source.body, "releases")
	return reflect.DeepEqual(source, projected)
}

// ValidateBrowsedRecording checks a stored top-level Recording without inferring releases.
func ValidateBrowsedRecording(id string, raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if !validMBID(id) || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	genres, err := DecodeGenres(fields["genres"])
	return err == nil && genres != nil && validBrowsedRecording(raw, fields, id)
}

// BrowseRecordingsByRelease requires every track's recording ID, including repeats.
// On success, IDs absent from the result still need a direct lookup.
func (p *Provider) BrowseRecordingsByRelease(ctx context.Context, releaseID string, expected []string) (map[string]BrowsedRecording, error) {
	if !validMBID(releaseID) {
		return nil, errors.New("invalid musicbrainz release id")
	}
	remaining := make(map[string]int)
	for _, id := range expected {
		if !validMBID(id) {
			return nil, errors.New("invalid musicbrainz recording id")
		}
		remaining[strings.ToLower(id)]++
	}

	result := make(map[string]BrowsedRecording)
	seen := make(map[string]recordingComparison)
	var invalid, conflicts int
	for offset := 0; offset < len(expected); {
		items, err := p.recordingPage(ctx, releaseID, offset, len(expected))
		if err != nil {
			return nil, err
		}
		for index, hit := range items {
			id, raw := hit.id, hit.raw
			if remaining[id] == 0 {
				return nil, ErrInvalidResponse
			}
			remaining[id]--

			previous, found := seen[id]
			if found && previous.body == nil { // A rejected ID stays rejected across pages.
				continue
			}
			if !hit.usable {
				invalid++
				seen[id] = recordingComparison{}
				delete(result, id)
				continue
			}
			item := BrowsedRecording{Raw: raw, ReleaseID: releaseID, Offset: offset, Index: index, Count: len(expected), source: p.endpoint}
			item.seal = item.identity()
			if !found && remaining[id] == 0 {
				result[id] = item
				continue
			}
			current := recordingForComparison(raw, id)
			if current.body == nil || found && previous.conflicts(current) {
				conflicts++
				seen[id] = recordingComparison{}
				delete(result, id)
				continue
			}
			if !found || len(previous.relations) == 0 && len(current.relations) != 0 {
				if remaining[id] > 0 {
					seen[id] = current
				}
				result[id] = item
			}
		}
		offset += len(items)
	}
	if invalid+conflicts != 0 {
		slog.InfoContext(ctx, "musicbrainz recording browse exclusions", "invalid", invalid, "conflicts", conflicts)
	}
	return result, nil
}

type recordingPageItem struct {
	id     string
	raw    json.RawMessage
	usable bool
}

func (p *Provider) recordingPage(ctx context.Context, releaseID string, offset, total int) (output []recordingPageItem, failure error) {
	ctx, cancel, collector := p.callContext(ctx, requestReleaseRecordingBrowse)
	defer cancel()
	defer finishDelivery(ctx, collector, &output, &failure)
	defer collector.markDispatchFailure(&failure)
	params := pageQuery(offset, RecordingBrowseLimit)
	params.Set("release", releaseID)
	params.Set("inc", "artist-credits isrcs genres work-level-rels work-rels artist-rels")
	var page map[string]json.RawMessage
	if err := p.getPage(ctx, collector, "/recording", params, &page); err != nil {
		return nil, err
	}
	var count, start int
	if page["error"] != nil || isMissingOrNull(page["recording-count"]) ||
		json.Unmarshal(page["recording-count"], &count) != nil || count != total ||
		isMissingOrNull(page["recording-offset"]) || json.Unmarshal(page["recording-offset"], &start) != nil || start != offset {
		return nil, ErrInvalidResponse
	}
	items, err := lookupArray(page["recordings"])
	if err != nil || len(items) == 0 || len(items) > RecordingBrowseLimit || len(items) > total-offset {
		return nil, ErrInvalidResponse
	}
	// Classify every copy before Complete, including on replay. Keep excluded
	// positions for multiplicity, duplicate rejection and the original indexes.
	output = make([]recordingPageItem, len(items))
	var invalidGenres int
	for i, item := range items {
		var fields map[string]json.RawMessage
		var id string
		if json.Unmarshal(item, &fields) != nil || unmarshalString(fields["id"], &id) != nil || !validMBID(id) {
			return nil, ErrInvalidResponse
		}
		if err := json.Unmarshal(item, &recordingTagIDs[browseTagID]{}); errors.Is(err, errZeroBrowseTagID) {
			return nil, ErrInvalidResponse
		}
		output[i] = recordingPageItem{id: strings.ToLower(id), raw: item}
		genres, err := DecodeGenres(fields["genres"])
		if errors.Is(err, errZeroGenreID) {
			return nil, ErrInvalidResponse
		}
		if err != nil || genres == nil {
			invalidGenres++
			continue
		}
		output[i].usable = validBrowsedRecording(item, fields, output[i].id)
	}
	// A partial page cannot decide the outcome for other pages.
	if invalidGenres == total {
		return nil, ErrInvalidResponse
	}
	return output, nil
}

type recordingComparison struct {
	body      map[string]any
	relations []any
}

func (c recordingComparison) conflicts(other recordingComparison) bool {
	return !reflect.DeepEqual(c.body, other.body) ||
		len(c.relations) > 0 && len(other.relations) > 0 && !reflect.DeepEqual(c.relations, other.relations)
}

func validBrowsedRecording(raw json.RawMessage, fields map[string]json.RawMessage, id string) bool {
	for key := range fields {
		if strings.HasPrefix(key, "__") {
			return false
		}
	}
	var recording mb.Recording
	var length int // Explicit null is an unknown duration. A missing field is invalid.
	if fields["error"] != nil || !validRecordingTagIDs(raw) || json.Unmarshal(raw, &recording) != nil || strings.TrimSpace(recording.Title) == "" ||
		validateLookupEntity(fields, id, string(recording.ID), recording.Title) != nil ||
		json.Unmarshal(fields["length"], &length) != nil || length < 0 ||
		recording.ArtistCredit == nil || validateLookupCredits(fields) != nil ||
		recording.Genres == nil || recording.ISRCs == nil || recording.Relations == nil ||
		fields["releases"] != nil && recording.Releases == nil {
		return false
	}
	for _, code := range recording.ISRCs {
		if strings.TrimSpace(string(code)) == "" {
			return false
		}
	}
	for _, rel := range recording.Relations {
		if strings.TrimSpace(rel.Type) == "" {
			return false
		}
		switch rel.TargetType {
		case "artist":
			if rel.Artist == nil || !validMBID(string(rel.Artist.ID)) {
				return false
			}
		case "work":
			if rel.Work == nil || !validMBID(string(rel.Work.ID)) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Normalize only the comparison copy. Credits and relations retain their order.
func recordingForComparison(raw json.RawMessage, id string) recordingComparison {
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&object) != nil {
		return recordingComparison{}
	}
	relations, ok := object["relations"].([]any)
	if !ok {
		return recordingComparison{}
	}
	for _, key := range []string{"genres", "isrcs"} {
		items, ok := object[key].([]any)
		if !ok {
			return recordingComparison{}
		}
		keys := make([]string, len(items))
		for i, item := range items {
			data, err := json.Marshal(item)
			if err != nil {
				return recordingComparison{}
			}
			keys[i] = string(data)
		}
		slices.Sort(keys)
		object[key] = keys
	}
	if id != "" {
		object["id"] = id
	}
	delete(object, "relations")
	return recordingComparison{body: object, relations: relations}
}
