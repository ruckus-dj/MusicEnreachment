package persistence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/applemusic"
	"github.com/uptrace/bun"
)

const (
	// MaxLibraryArtistPhotoBytes bounds one stored artist thumbnail. The
	// provider request already asks for a small tile; this is a defensive cap.
	MaxLibraryArtistPhotoBytes = 1 << 20
	// MaxLibraryArtistPhotoDimension bounds both stored thumbnail axes. The
	// provider is asked for a 330-pixel tile; 400 also covers a small original.
	MaxLibraryArtistPhotoDimension = 400
	// MaxLibraryArtistPhotoOriginalBytes bounds the optional original artist
	// image stored beside the thumbnail. It is large enough for a provider
	// original but still a defensive cap on one row.
	MaxLibraryArtistPhotoOriginalBytes = 16 << 20
)

// Supported artist photo attribution providers. Wikimedia Commons remains the
// default so rows written before Apple Music support keep their identity.
const (
	LibraryArtistPhotoProviderWikimediaCommons = "wikimedia_commons"
	LibraryArtistPhotoProviderAppleMusic       = "apple_music"
)

var ErrLibraryArtistPhotoNotFound = errors.New("library artist photo not found")

// LibraryArtistPhotoRecord is one durable, verified artist photograph. The
// identity is the exact MusicBrainz artist MBID and the MusicBrainz
// configuration identity that produced the attribution, not a mutable local
// artist row.
type LibraryArtistPhotoRecord struct {
	ConfigIdentity string
	ArtistMBID     uuid.UUID
	Provider       string
	ImageURL       string
	SourceURL      string
	Author         string
	License        string
	LicenseURL     *string
	Data           []byte
	MIME           string
	SHA256         []byte
	SizeBytes      int64
	Width          int
	Height         int
	// OriginalData and OriginalMIME carry the provider original when one was
	// verified. Both are empty for legacy rows and when only the thumbnail is
	// available; reads deliberately never return the original bytes.
	OriginalData []byte
	OriginalMIME string
	FetchedAt    time.Time
}

// SaveLibraryArtistPhoto validates and stores one bounded thumbnail together
// with its verified attribution and, when present, the provider original.
// Re-saving the same identity replaces the tile, attribution and original
// atomically.
func (repository *LibraryRepository) SaveLibraryArtistPhoto(ctx context.Context, record LibraryArtistPhotoRecord) error {
	normalized, err := validateLibraryArtistPhotoRecord(record, false)
	if err != nil {
		return fmt.Errorf("save library artist photo: %w", err)
	}
	var originalData, originalMIME, originalSHA256, originalSizeBytes any
	if normalized.OriginalData != nil {
		digest := sha256.Sum256(normalized.OriginalData)
		originalData = normalized.OriginalData
		originalMIME = normalized.OriginalMIME
		originalSHA256 = digest[:]
		originalSizeBytes = int64(len(normalized.OriginalData))
	}
	return repository.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := guardMediaWrite(ctx, tx); err != nil {
			return err
		}
		var changed bool
		err := tx.NewRaw(`INSERT INTO library_artist_photo
		(config_identity, artist_mbid, provider, image_url, source_url, author, license, license_url,
		 image_data, image_mime, image_sha256, image_size_bytes, image_width, image_height,
		 original_data, original_mime, original_sha256, original_size_bytes, fetched_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, now())
		ON CONFLICT (config_identity, artist_mbid) DO UPDATE SET
			provider=EXCLUDED.provider,
			image_url=EXCLUDED.image_url, source_url=EXCLUDED.source_url,
			author=EXCLUDED.author, license=EXCLUDED.license, license_url=EXCLUDED.license_url,
			image_data=EXCLUDED.image_data, image_mime=EXCLUDED.image_mime,
			image_sha256=EXCLUDED.image_sha256, image_size_bytes=EXCLUDED.image_size_bytes,
			image_width=EXCLUDED.image_width, image_height=EXCLUDED.image_height,
			original_data=EXCLUDED.original_data, original_mime=EXCLUDED.original_mime,
			original_sha256=EXCLUDED.original_sha256, original_size_bytes=EXCLUDED.original_size_bytes,
			fetched_at=EXCLUDED.fetched_at, updated_at=now()
		RETURNING old.artist_mbid IS NULL OR
			(old.image_url,old.source_url,old.author,old.license,old.license_url,old.image_sha256,
			 old.image_size_bytes,old.image_width,old.image_height,old.original_sha256,old.original_size_bytes,old.fetched_at)
			IS DISTINCT FROM
			(new.image_url,new.source_url,new.author,new.license,new.license_url,new.image_sha256,
			 new.image_size_bytes,new.image_width,new.image_height,new.original_sha256,new.original_size_bytes,new.fetched_at)`,
			normalized.ConfigIdentity, normalized.ArtistMBID, normalized.Provider, normalized.ImageURL, normalized.SourceURL,
			normalized.Author, normalized.License, normalized.LicenseURL,
			normalized.Data, normalized.MIME, normalized.SHA256, normalized.SizeBytes,
			normalized.Width, normalized.Height, originalData, originalMIME, originalSHA256,
			originalSizeBytes, normalized.FetchedAt).Scan(ctx, &changed)
		if err != nil {
			return fmt.Errorf("save library artist photo: %w", err)
		}
		if !changed {
			return nil
		}
		return notifyProviderLibraryTargets(ctx, tx, `SELECT 'artist', b.local_artist_id FROM provider_local_artist b
			JOIN provider_artist a ON (a.provider_id,a.id)=(b.provider_id,b.provider_artist_id)
			WHERE lower(a.provider_key)=?`, normalized.ArtistMBID.String())
	})
}

// ReadLibraryArtistPhoto returns one stored photo by exact provider identity.
// It selects only the bounded thumbnail columns, so legacy rows and rows with
// an original are both served from the same thumbnail path.
func (repository *LibraryRepository) ReadLibraryArtistPhoto(ctx context.Context, configIdentity, artistMBID string) (LibraryArtistPhotoRecord, error) {
	identity, err := canonicalArtistPhotoConfigIdentity(configIdentity)
	if err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("read library artist photo: %w", err)
	}
	mbid, err := canonicalArtistPhotoMBID(artistMBID)
	if err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("read library artist photo: %w", err)
	}
	record := LibraryArtistPhotoRecord{ConfigIdentity: identity, ArtistMBID: mbid}
	err = repository.db.NewRaw(`SELECT provider, image_url, source_url, author, license, license_url,
		image_data, image_mime, image_sha256, image_size_bytes, image_width, image_height, fetched_at
		FROM library_artist_photo WHERE config_identity=? AND artist_mbid=?`, identity, mbid).
		Scan(ctx, &record.Provider, &record.ImageURL, &record.SourceURL, &record.Author, &record.License, &record.LicenseURL,
			&record.Data, &record.MIME, &record.SHA256, &record.SizeBytes, &record.Width, &record.Height, &record.FetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return LibraryArtistPhotoRecord{}, ErrLibraryArtistPhotoNotFound
	}
	if err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("read library artist photo: %w", err)
	}
	if _, err := validateLibraryArtistPhotoRecord(record, true); err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("read library artist photo: %w", err)
	}
	return record, nil
}

func canonicalArtistPhotoConfigIdentity(value string) (string, error) {
	if value == "" || value != strings.TrimSpace(value) || len(value) > 512 || strings.ContainsRune(value, 0) {
		return "", errors.New("config identity is invalid")
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return "", errors.New("config identity is invalid")
		}
	}
	return value, nil
}

func canonicalArtistPhotoMBID(value string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(strings.TrimSpace(value))
	if err != nil || parsed == uuid.Nil || !strings.EqualFold(strings.TrimSpace(value), parsed.String()) {
		return uuid.Nil, errors.New("artist MBID is invalid")
	}
	return parsed, nil
}

func validateLibraryArtistPhotoRecord(record LibraryArtistPhotoRecord, verifyDigest bool) (LibraryArtistPhotoRecord, error) {
	identity, err := canonicalArtistPhotoConfigIdentity(record.ConfigIdentity)
	if err != nil {
		return LibraryArtistPhotoRecord{}, err
	}
	if record.ArtistMBID == uuid.Nil {
		return LibraryArtistPhotoRecord{}, errors.New("artist MBID is invalid")
	}
	provider, ok := canonicalArtistPhotoProvider(record.Provider)
	if !ok {
		return LibraryArtistPhotoRecord{}, errors.New("provider is invalid")
	}
	imageURL, ok := canonicalArtistPhotoImageURL(record.ImageURL, provider)
	if !ok {
		return LibraryArtistPhotoRecord{}, errors.New("image URL is invalid")
	}
	sourceURL, ok := canonicalArtistPhotoSourceURL(record.SourceURL, provider)
	if !ok {
		return LibraryArtistPhotoRecord{}, errors.New("source URL is invalid")
	}
	author, err := boundedArtistPhotoText(record.Author, 512, false)
	if err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("author is invalid: %w", err)
	}
	// Apple Music supplies no license, while Commons attribution always did.
	license, err := boundedArtistPhotoText(record.License, 512, provider != LibraryArtistPhotoProviderAppleMusic)
	if err != nil {
		return LibraryArtistPhotoRecord{}, fmt.Errorf("license is invalid: %w", err)
	}
	licenseURL, ok := canonicalArtistPhotoLicenseURL(record.LicenseURL, provider)
	if record.LicenseURL != nil && !ok {
		return LibraryArtistPhotoRecord{}, errors.New("license URL is invalid")
	}
	if provider == LibraryArtistPhotoProviderAppleMusic && record.LicenseURL != nil {
		return LibraryArtistPhotoRecord{}, errors.New("license URL is invalid")
	}
	mime, ok := canonicalArtistPhotoMIME(record.MIME)
	if !ok {
		return LibraryArtistPhotoRecord{}, errors.New("image MIME type is unsupported")
	}
	if len(record.Data) == 0 || len(record.Data) > MaxLibraryArtistPhotoBytes {
		return LibraryArtistPhotoRecord{}, errors.New("image size is unsupported")
	}
	if record.Width <= 0 || record.Height <= 0 ||
		record.Width > MaxLibraryArtistPhotoDimension || record.Height > MaxLibraryArtistPhotoDimension {
		return LibraryArtistPhotoRecord{}, errors.New("image dimensions are unsupported")
	}
	originalMIME, hasOriginal, err := validateLibraryArtistPhotoOriginal(record.OriginalData, record.OriginalMIME)
	if err != nil {
		return LibraryArtistPhotoRecord{}, err
	}
	digest := sha256.Sum256(record.Data)
	if verifyDigest {
		if len(record.SHA256) != sha256.Size || !bytes.Equal(record.SHA256, digest[:]) {
			return LibraryArtistPhotoRecord{}, errors.New("image digest does not match its bytes")
		}
		if record.SizeBytes != int64(len(record.Data)) {
			return LibraryArtistPhotoRecord{}, errors.New("image size does not match its bytes")
		}
	}
	normalized := record
	normalized.ConfigIdentity = identity
	normalized.Provider = provider
	normalized.ImageURL = imageURL
	normalized.SourceURL = sourceURL
	normalized.Author = author
	normalized.License = license
	normalized.LicenseURL = licenseURL
	normalized.MIME = mime
	normalized.SHA256 = digest[:]
	normalized.SizeBytes = int64(len(record.Data))
	normalized.OriginalData = nil
	normalized.OriginalMIME = ""
	if hasOriginal {
		normalized.OriginalData = record.OriginalData
		normalized.OriginalMIME = originalMIME
	}
	if normalized.FetchedAt.IsZero() {
		normalized.FetchedAt = time.Now().UTC()
	}
	return normalized, nil
}

// validateLibraryArtistPhotoOriginal accepts the legacy/thumbnail-only state
// (both fields empty) or a complete original envelope under the same MIME
// allowlist and 16 MiB cap as the rest of the photo storage.
func validateLibraryArtistPhotoOriginal(data []byte, mime string) (string, bool, error) {
	canonicalMIME := strings.ToLower(strings.TrimSpace(mime))
	if len(data) == 0 && canonicalMIME == "" {
		return "", false, nil
	}
	if len(data) == 0 || canonicalMIME == "" {
		return "", false, errors.New("original image is incomplete")
	}
	if len(data) > MaxLibraryArtistPhotoOriginalBytes {
		return "", false, errors.New("original image size is unsupported")
	}
	canonicalMIME, ok := canonicalArtistPhotoMIME(canonicalMIME)
	if !ok {
		return "", false, errors.New("original image MIME type is unsupported")
	}
	if !validArtistPhotoOriginalEnvelope(canonicalMIME, data) {
		return "", false, errors.New("original image envelope is invalid")
	}
	return canonicalMIME, true, nil
}

func canonicalArtistPhotoMIME(value string) (string, bool) {
	mime := strings.ToLower(strings.TrimSpace(value))
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return mime, true
	default:
		return "", false
	}
}

// validArtistPhotoOriginalEnvelope rejects empty or truncated signatures so a
// corrupt original cannot be committed, without decoding the provider image in
// the persistence layer.
func validArtistPhotoOriginalEnvelope(mime string, data []byte) bool {
	switch mime {
	case "image/png":
		return bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n"))
	case "image/jpeg":
		return bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff})
	case "image/webp":
		return len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP"))
	case "image/gif":
		return bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))
	default:
		return false
	}
}

func boundedArtistPhotoText(value string, limit int, required bool) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		if required {
			return "", errors.New("value is required")
		}
		return "", nil
	}
	if len([]rune(trimmed)) > limit {
		return "", errors.New("value is too long")
	}
	for _, character := range trimmed {
		if unicode.IsControl(character) || unicode.Is(unicode.Cf, character) {
			return "", errors.New("value contains control characters")
		}
	}
	return trimmed, nil
}

func canonicalArtistPhotoProvider(value string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", LibraryArtistPhotoProviderWikimediaCommons:
		return LibraryArtistPhotoProviderWikimediaCommons, true
	case LibraryArtistPhotoProviderAppleMusic:
		return LibraryArtistPhotoProviderAppleMusic, true
	default:
		return "", false
	}
}

func canonicalArtistPhotoImageURL(raw, provider string) (string, bool) {
	if provider == LibraryArtistPhotoProviderAppleMusic {
		return canonicalAppleMusicArtistURL(raw)
	}
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") ||
		value.User != nil || value.RawQuery != "" || value.Fragment != "" || path.Clean(value.Path) != value.Path {
		return "", false
	}
	if !strings.HasPrefix(value.Path, "/wikipedia/commons/") {
		return "", false
	}
	switch strings.ToLower(value.Hostname()) {
	case "upload.wikimedia.org":
		return value.String(), true
	case "thumb.wikimedia.org":
		if strings.HasPrefix(value.Path, "/wikipedia/commons/thumb/") {
			return value.String(), true
		}
	}
	return "", false
}

func canonicalArtistPhotoSourceURL(raw, provider string) (string, bool) {
	if provider == LibraryArtistPhotoProviderAppleMusic {
		return canonicalAppleMusicArtistURL(raw)
	}
	value, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") ||
		!strings.EqualFold(value.Hostname(), "commons.wikimedia.org") ||
		value.User != nil || value.RawQuery != "" || value.Fragment != "" || path.Clean(value.Path) != value.Path {
		return "", false
	}
	const prefix = "/wiki/File:"
	if !strings.HasPrefix(value.Path, prefix) || len(value.Path) <= len(prefix) {
		return "", false
	}
	return value.String(), true
}

func canonicalArtistPhotoLicenseURL(raw *string, provider string) (*string, bool) {
	if raw == nil {
		return nil, true
	}
	if provider == LibraryArtistPhotoProviderAppleMusic {
		return nil, false
	}
	value, err := url.Parse(strings.TrimSpace(*raw))
	if err != nil || value.Scheme != "https" || (value.Port() != "" && value.Port() != "443") ||
		!strings.EqualFold(value.Hostname(), "creativecommons.org") ||
		value.User != nil || value.RawQuery != "" || value.Fragment != "" {
		return nil, false
	}
	if !strings.HasPrefix(value.Path, "/licenses/") && !strings.HasPrefix(value.Path, "/publicdomain/") {
		return nil, false
	}
	normalized := value.String()
	return &normalized, true
}

// canonicalAppleMusicArtistURL accepts only a canonical direct artist page on
// the public Apple Music host. The integration validator is reused so storage
// cannot drift from the downloader's exact-URL contract.
func canonicalAppleMusicArtistURL(raw string) (string, bool) {
	return applemusic.NormalizeArtistURL(raw)
}
