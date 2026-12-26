package persistence

import (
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

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/fileversion"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching"
	"github.com/ruckus/MusicEnreachment/backend/internal/matching/textnorm"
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
		VariantID                    domain.IncomingMemberID
		RootID, WorkID, LocationID   uuid.UUID
		ConfiguredPath, RelativePath string
		SizeBytes                    int64
		Mtime                        time.Time
	}
	type captureValue struct {
		LocationID     uuid.UUID
		RelativePath   string
		MediaVariantID *domain.MediaVariantID
		SourceSHA256   *domain.MediaVariantID
		Tags           currentArtistTags
		Probe          currentArtistProbe
		HasFingerprint bool
		Identification domain.MusicBrainzIDs
		AcoustIDScores map[string]float64
	}
	values := struct {
		GroupID                uuid.UUID
		Threshold              string
		Locations              []locationValue
		Captures               []captureValue
		ConflictingFingerprint map[domain.MediaVariantID]bool
	}{
		GroupID: input.GroupID, Threshold: threshold,
		Locations: make([]locationValue, 0, len(input.Locations)), Captures: make([]captureValue, 0, len(input.Captures)),
		ConflictingFingerprint: make(map[domain.MediaVariantID]bool),
	}
	for _, location := range input.Locations {
		values.Locations = append(values.Locations, locationValue{
			VariantID: location.VariantID,
			RootID:    location.RootID, WorkID: location.WorkID, LocationID: location.LocationID,
			ConfiguredPath: location.ConfiguredPath, RelativePath: location.RelativePath,
			SizeBytes: location.SizeBytes, Mtime: fileversion.NormalizeMTime(location.Mtime),
		})
	}
	first := make(map[domain.MediaVariantID]int)
	scoring := make([]IncomingGroupingCapture, 0, len(input.Captures))
	for _, capture := range input.Captures {
		if capture.VariantID == nil {
			return "", nil, ErrIncomingMatchConflict
		}
		tags, err := currentArtistScoringTags(capture.Tags, capture.TagEncoding)
		if err != nil {
			return "", nil, err
		}
		value := captureValue{
			LocationID: capture.LocationID, RelativePath: capture.RelativePath,
			MediaVariantID: capture.MediaVariantID, SourceSHA256: capture.VariantID,
			Tags: tags, Probe: currentArtistScoringProbe(capture.ProbeResult),
			HasFingerprint: capture.HasLocalFingerprint(),
			Identification: capture.Identification,
			AcoustIDScores: capture.AcoustIDScores,
		}
		if index, ok := first[*capture.VariantID]; ok {
			prior := scoring[index]
			priorValue := values.Captures[index]
			if !reflect.DeepEqual(priorValue.Tags, value.Tags) || !reflect.DeepEqual(priorValue.Probe, value.Probe) {
				return "", nil, fmt.Errorf("current artist member %s has conflicting effective source values: %w", capture.VariantID, ErrIncomingMatchConflict)
			}
			// Compare actual values above, then reuse the first real observation
			// for legacy scoring-only raw comparisons. All location coordinates
			// and the original captures remain available to their own consumers.
			capture.Tags, capture.TagEncoding = prior.Tags, prior.TagEncoding
			capture.CaptureAnalysisID, capture.MetadataWinner = prior.CaptureAnalysisID, prior.MetadataWinner
			capture.MetadataObservedAt, capture.MetadataProvenance = prior.MetadataObservedAt, prior.MetadataProvenance
			capture.ProbeResult, capture.ProbeWinner = prior.ProbeResult, prior.ProbeWinner
			bothAbsent := currentArtistFingerprintAbsent(prior) && currentArtistFingerprintAbsent(capture)
			if !bothAbsent && !SameAcoustIDFingerprintIdentity(prior, capture) {
				values.ConflictingFingerprint[*capture.VariantID] = true
			}
		} else {
			first[*capture.VariantID] = len(scoring)
		}
		values.Captures = append(values.Captures, value)
		scoring = append(scoring, capture)
	}
	digest, err := digestCurrentArtistValues("melo:matching:artist-current:target:v2", values)
	return digest, scoring, err
}

func (capture IncomingGroupingCapture) HasLocalFingerprint() bool {
	return capture.Fingerprint != nil && strings.TrimSpace(*capture.Fingerprint) != ""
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
	Track, TrackTotal, Disc, DiscTotal *int
	Year                               *int
	DiscNumbers                        []string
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
	tags, _, err := tagencoding.ProjectSaved(tags, correction)
	if err != nil {
		return currentArtistTags{}, fmt.Errorf("project current artist scoring tags: %w", err)
	}
	fields := make(map[string][]string)
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		var name string
		switch strings.ToUpper(strings.TrimSpace(key)) {
		case "DATE", "YEAR":
			name = "date"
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
	track, tracks := matching.PositionAndTotal(fields["track"], fields["track_total"])
	disc, discs := matching.PositionAndTotal(fields["disc"], fields["disc_total"])
	result := currentArtistTags{
		Album: fields["album"], Title: fields["title"],
		AlbumArtist: textnorm.ArtistValues(fields["album_artist"], fields["artist"]),
		Artist:      textnorm.ArtistValues(fields["artist"], fields["album_artist"]),
		Track:       track, TrackTotal: tracks, Disc: disc, DiscTotal: discs,
		Year: matching.ReleaseYear(fields["date"]),
	}
	// A free file on a multi-disc release needs an unambiguous disc.
	if len(fields["disc"]) > 1 {
		result.DiscNumbers = fields["disc"]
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
