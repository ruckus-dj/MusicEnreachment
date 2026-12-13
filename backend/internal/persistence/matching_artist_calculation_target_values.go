package persistence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/tagencoding"
)

func digestCurrentArtistValues(domain string, values any) (string, error) {
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", fmt.Errorf("encode %s witness: %w", domain, err)
	}
	digest := sha256.Sum256(append([]byte(domain+"\x00"), encoded...))
	return hex.EncodeToString(digest[:]), nil
}

func projectCurrentArtistTarget(input CurrentArtistCalculationInput, threshold string) (string, []IncomingGroupingCapture, error) {
	type locationValue struct {
		VariantID, RootID, WorkID, LocationID uuid.UUID
		ConfiguredPath, RelativePath          string
		SizeBytes                             int64
		Mtime                                 time.Time
	}
	type captureValue struct {
		LocationID     uuid.UUID
		MediaVariantID *uuid.UUID
		SourceSHA256   []byte
		Tags           currentArtistTags
		Probe          currentArtistProbe
	}
	values := struct {
		GroupID                uuid.UUID
		Policy, Threshold      string
		Locations              []locationValue
		Captures               []captureValue
		ConflictingFingerprint map[uuid.UUID]bool
	}{
		GroupID: input.GroupID, Policy: MatchingLayoutPolicyVersion, Threshold: threshold,
		Locations: make([]locationValue, 0, len(input.Locations)), Captures: make([]captureValue, 0, len(input.Captures)),
		ConflictingFingerprint: make(map[uuid.UUID]bool),
	}
	for _, location := range input.Locations {
		values.Locations = append(values.Locations, locationValue{
			VariantID: location.VariantID, RootID: location.RootID, WorkID: location.WorkID, LocationID: location.LocationID,
			ConfiguredPath: location.ConfiguredPath, RelativePath: location.RelativePath,
			SizeBytes: location.SizeBytes, Mtime: fileversion.NormalizeMTime(location.Mtime),
		})
	}
	first := make(map[uuid.UUID]int)
	scoring := make([]IncomingGroupingCapture, 0, len(input.Captures))
	for _, capture := range input.Captures {
		tags, err := currentArtistScoringTags(capture.Tags, capture.TagEncoding)
		if err != nil {
			return "", nil, err
		}
		value := captureValue{
			LocationID: capture.LocationID, MediaVariantID: capture.MediaVariantID, SourceSHA256: capture.SourceSHA256,
			Tags: tags, Probe: currentArtistScoringProbe(capture.ProbeResult),
		}
		if index, ok := first[capture.VariantID]; ok {
			prior := scoring[index]
			priorValue := values.Captures[index]
			if !reflect.DeepEqual(priorValue.Tags, value.Tags) || !reflect.DeepEqual(priorValue.Probe, value.Probe) ||
				!bytes.Equal(priorValue.SourceSHA256, value.SourceSHA256) {
				return "", nil, fmt.Errorf("current artist member %s has conflicting effective source values: %w", capture.VariantID, ErrIncomingMatchConflict)
			}
			// Compare actual values above, then reuse the first real observation
			// for legacy scoring-only raw comparisons. All location coordinates
			// and the original captures remain available to their own consumers.
			capture.Tags, capture.TagEncoding = prior.Tags, prior.TagEncoding
			capture.CaptureAnalysisID, capture.MetadataWinner = prior.CaptureAnalysisID, prior.MetadataWinner
			capture.MetadataObservedAt, capture.MetadataProvenance = prior.MetadataObservedAt, prior.MetadataProvenance
			capture.ProbeResult, capture.ProbeWinner = prior.ProbeResult, prior.ProbeWinner
			if currentArtistFingerprintValuesEqual(prior, capture) {
				capture.FingerprintResultID, capture.FingerprintWinner = prior.FingerprintResultID, prior.FingerprintWinner
			}
			bothAbsent := currentArtistFingerprintAbsent(prior) && currentArtistFingerprintAbsent(capture)
			if !bothAbsent && !SameAcoustIDFingerprintIdentity(prior, capture) {
				values.ConflictingFingerprint[capture.VariantID] = true
			}
		} else {
			first[capture.VariantID] = len(scoring)
		}
		values.Captures = append(values.Captures, value)
		scoring = append(scoring, capture)
	}
	digest, err := digestCurrentArtistValues("melo:matching:artist-current:target:v1", values)
	return digest, scoring, err
}

func currentArtistFingerprintValuesEqual(a, b IncomingGroupingCapture) bool {
	return equalCurrentArtistOptional(a.Fingerprint, b.Fingerprint) &&
		equalCurrentArtistOptional(a.FingerprintDuration, b.FingerprintDuration) &&
		equalCurrentArtistOptional(a.FingerprintVersion, b.FingerprintVersion) &&
		equalCurrentArtistOptional(a.FingerprintAlgorithmNamespace, b.FingerprintAlgorithmNamespace) &&
		equalCurrentArtistOptional(a.FingerprintAlgorithmID, b.FingerprintAlgorithmID) &&
		equalCurrentArtistOptional(a.FingerprintParserVersion, b.FingerprintParserVersion)
}

func equalCurrentArtistOptional[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func currentArtistFingerprintAbsent(capture IncomingGroupingCapture) bool {
	return capture.FingerprintResultID == nil && capture.FingerprintWinner == nil && capture.Fingerprint == nil
}

// Only the container duration (and whether the response parses) is consumed by
// layout pair scoring. Codec details, probe tags, and timestamps are not.
type currentArtistProbe struct {
	Malformed  bool
	DurationMS *int64
}

func currentArtistScoringProbe(raw json.RawMessage) currentArtistProbe {
	if len(raw) == 0 || string(raw) == "{}" {
		return currentArtistProbe{}
	}
	response, ok := matchingRawObject(raw)
	format, formatOK := matchingRawObject(response["format"])
	var streams []map[string]json.RawMessage
	if !ok || !formatOK || json.Unmarshal(response["streams"], &streams) != nil || streams == nil {
		return currentArtistProbe{Malformed: true}
	}
	audio := false
	for _, stream := range streams {
		var codec *string
		if json.Unmarshal(stream["codec_type"], &codec) != nil || codec == nil {
			return currentArtistProbe{Malformed: true}
		}
		audio = audio || *codec == "audio"
	}
	if !audio {
		return currentArtistProbe{Malformed: true}
	}
	var literal json.Number
	if json.Unmarshal(format["duration"], &literal) != nil {
		// Durations reported as strings can include a leading '+' or dot.
		literal = json.Number(jsonString(format["duration"]))
	}
	return currentArtistProbe{DurationMS: currentArtistDurationMS(strings.TrimSpace(string(literal)))}
}

// Match the scorer's exact decimal-to-ms rounding without using binary
// floating point or allocating space proportional to an input exponent.
func currentArtistDurationMS(literal string) *int64 {
	negative := strings.HasPrefix(literal, "-")
	mantissa := trimCurrentArtistDecimalSign(literal)
	exponent := 0
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		suffix := mantissa[i+1:]
		mantissa = mantissa[:i]
		signed := strings.HasPrefix(suffix, "-")
		digits := trimCurrentArtistDecimalSign(suffix)
		if digits == "" || !currentArtistDecimalDigits(digits) {
			return nil
		}
		for i := 0; i < len(digits) && exponent < 1<<30; i++ {
			exponent = int(min(1<<30, int64(exponent)*10+int64(digits[i]-'0')))
		}
		if signed {
			exponent = -exponent
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := whole + fraction
	if digits == "" || !currentArtistDecimalDigits(digits) {
		return nil
	}
	significant := strings.TrimLeft(digits, "0")
	if significant == "" {
		return new(int64)
	}
	if negative {
		return nil
	}
	places := len(whole) - (len(digits) - len(significant)) + exponent + 3
	switch {
	case places < 0:
		return new(int64)
	case places == 0:
		value := int64(0)
		if significant[0] >= '5' {
			value = 1
		}
		return &value
	case places > 19:
		return nil
	}
	kept := significant[:min(places, len(significant))]
	kept += strings.Repeat("0", places-len(kept))
	value, err := strconv.ParseInt(kept, 10, 64)
	if err != nil {
		return nil
	}
	if places < len(significant) && significant[places] >= '5' {
		if value == math.MaxInt64 {
			return nil
		}
		value++
	}
	return &value
}

func trimCurrentArtistDecimalSign(value string) string {
	if len(value) != 0 && (value[0] == '+' || value[0] == '-') {
		return value[1:]
	}
	return value
}

func currentArtistDecimalDigits(value string) bool {
	return !strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' })
}

type currentArtistTags struct {
	Album, AlbumArtist, Title, Artist  []string
	Track, TrackTotal, Disc, DiscTotal int
	ReleaseIDs, InvalidReleases        []string
	RecordingIDs, InvalidRecordings    []string
}

// Match the scorer's tag aliases and automatic overlay. Other tag values and
// the overlay's diagnostics/candidates do not change the calculation.
func currentArtistScoringTags(observed, correction json.RawMessage) (currentArtistTags, error) {
	var tags map[string][]string
	if err := json.Unmarshal(observed, &tags); err != nil {
		return currentArtistTags{}, fmt.Errorf("decode current artist tags: %w", err)
	}
	if len(correction) > 0 {
		var report tagencoding.Report
		if err := json.Unmarshal(correction, &report); err != nil {
			return currentArtistTags{}, fmt.Errorf("decode current artist tag corrections: %w", err)
		}
		if report.Version != tagencoding.ReportVersion {
			return currentArtistTags{}, fmt.Errorf("unsupported current artist tag correction version %d", report.Version)
		}
		if len(report.Automatic.Entries) > 0 {
			var err error
			tags, err = report.Automatic.Apply(tags)
			if err != nil {
				return currentArtistTags{}, fmt.Errorf("apply current artist tag corrections: %w", err)
			}
		}
	}
	fields := make(map[string][]string)
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		var name string
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "ALBUM":
			name = "album"
		case "TITLE", "TRACKTITLE":
			name = "title"
		case "ARTIST":
			name = "artist"
		case "ALBUMARTIST", "ALBUM ARTIST", "ALBUM_ARTIST":
			name = "album_artist"
		case "TRACK", "TRACKNUMBER", "TRACK NUMBER", "TRACK_NUMBER":
			name = "track"
		case "TRACKTOTAL", "TOTALTRACKS", "TRACK TOTAL", "TRACK_TOTAL":
			name = "track_total"
		case "DISC", "DISCNUMBER", "DISC NUMBER", "DISC_NUMBER", "PARTNUMBER":
			name = "disc"
		case "DISCTOTAL", "TOTALDISCS", "DISC TOTAL", "DISC_TOTAL":
			name = "disc_total"
		case "MUSICBRAINZ_ALBUMID", "MUSICBRAINZ ALBUM ID", "MUSICBRAINZ_RELEASEID", "MUSICBRAINZ_RELEASE_ID", "RELEASEMBID":
			name = "release"
		case "MUSICBRAINZ_TRACKID", "MUSICBRAINZ RECORDING ID", "MUSICBRAINZ_RECORDINGID", "MUSICBRAINZ_RECORDING_ID":
			name = "recording"
		default:
			continue
		}
		fields[name] = append(fields[name], tags[key]...)
	}
	albumArtist := fields["album_artist"]
	if !slices.ContainsFunc(albumArtist, func(value string) bool {
		return strings.ContainsFunc(value, func(r rune) bool { return !unicode.IsSpace(r) && (r < 0x1c || r > 0x1f) })
	}) {
		albumArtist = append(albumArtist, fields["artist"]...)
	}
	position := func(key string) int {
		for _, raw := range fields[key] {
			if value, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && value > 0 {
				return value
			}
		}
		return 0
	}
	result := currentArtistTags{
		Album: fields["album"], AlbumArtist: albumArtist, Title: fields["title"], Artist: fields["artist"],
		Track: position("track"), TrackTotal: position("track_total"), Disc: position("disc"), DiscTotal: position("disc_total"),
	}
	result.ReleaseIDs, result.InvalidReleases = currentArtistTagIDs(fields["release"])
	result.RecordingIDs, result.InvalidRecordings = currentArtistTagIDs(fields["recording"])
	return result, nil
}

func currentArtistTagIDs(values []string) (valid, invalid []string) {
	seen := make(map[string]bool)
	for _, value := range values {
		id, err := uuid.Parse(strings.TrimSpace(value))
		if err == nil {
			value = id.String()
		}
		if seen[value] {
			continue
		}
		seen[value] = true
		if err != nil {
			invalid = append(invalid, value)
		} else {
			valid = append(valid, value)
		}
	}
	slices.Sort(valid)
	return valid, invalid
}
