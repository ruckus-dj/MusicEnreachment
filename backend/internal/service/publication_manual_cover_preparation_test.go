//go:build integration

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
	"go.senan.xyz/taglib"
)

func TestPublicationSimplePreparationManualCoverSourceFreeRewrite(t *testing.T) {
	ctx := context.Background()
	fixture := makeRewriteFixture(t)
	_ = os.Remove(filepath.Join(fixture.output, "current.mp3"))
	inputPath := filepath.Join(fixture.output, "current.flac")
	contents, err := os.ReadFile("../integrations/metadata/testdata/eg.flac")
	if err != nil {
		t.Fatal(err)
	}
	contents, err = flacFixtureWithoutPictures(contents)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inputPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	lyrics := "[ar:Artist]\r\n[00:01.00]Words\r\n"
	tags := map[string][]string{"TITLE": {"Track"}, "ARTIST": {"Artist"}, "LYRICS": {lyrics}}
	imageA := oversizedBaselineCoverPNG(t)
	if _, err := (metadata.Writer{}).Write(ctx, inputPath, tags, nil); err != nil {
		t.Fatal(err)
	}
	// Seed the legacy oversized baseline through TagLib directly. The metadata
	// writer intentionally rejects this image under the current cover guard.
	if err := taglib.WriteImage(inputPath, imageA); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime := info.Size(), info.ModTime().UnixMicro()
	digest := sha256.Sum256(mustRead(t, inputPath))
	input := fixture.input.Clone()
	input.Rewrite.RelativePath = "current.flac"
	input.Rewrite.Ownership = persistence.PublicationFileIdentity{SizeBytes: &size, MTime: &mtime, SHA256: hex.EncodeToString(digest[:])}
	input.Version, input.QualityPolicyVersion, input.Format = persistence.PublicationInputsVersion, publication.QualityPolicyVersion, publication.AudioFormatSource
	lossless := true
	input.Rewrite.AudioFacts = persistence.PersistedAudioFacts{StreamIndex: 0, Codec: "flac", Lossless: &lossless, Container: "flac", SupportedSourceContainer: true}
	input.DesiredTags = tags
	_, input.Tools, _ = pinnedToolFixture(t, true)
	releaseID, generation := uuid.New(), uuid.New()
	input.ManualCover = &persistence.PublicationManualCoverInput{ReleaseID: releaseID, AuthorityRevision: 4, SelectedGeneration: generation, AuthorityMode: "manual"}
	imageB := simpleCoverPNG(t, color.RGBA{B: 255, A: 255})
	mime := "image/png"
	coverDigest := sha256.Sum256(imageB)
	coverSize := int64(len(imageB))
	coverInput := &persistence.PublicationAttemptCoverInput{State: "value", ReleaseID: releaseID, Revision: 4, Mode: "manual", Generation: &generation, Bytes: imageB, MIME: &mime, SHA256: coverDigest[:], Size: &coverSize}
	thumbnail, err := publicationCoverThumbnail(ctx, t.TempDir(), coverInput)
	if err != nil {
		t.Fatal(err)
	}
	coverInput.TransformVersion = persistence.PublicationCoverTransformVersion
	coverInput.Derivative = publicationCoverDerivativeFixture(thumbnail.Data)
	stale := input.Clone()
	stale.DesiredTags["TITLE"] = []string{"Changed after freeze"}
	guardWriter := &manualCoverOnlyWriter{}
	_, err = (PublicationSimplePreparation{Commands: simplePreparationUnexpectedCommand{}, Metadata: guardWriter, MetadataReader: metadata.Reader{}, Validator: manualCoverObservationValidator{}, CoverInput: coverInput}).Prepare(ctx, stale, inputPath, filepath.Join(t.TempDir(), "stale-temp"), filepath.Join(t.TempDir(), "stale.flac"))
	if err == nil || guardWriter.calls != 0 {
		t.Fatalf("stale frozen tags error/calls = %v/%d, want pre-write rejection", err, guardWriter.calls)
	}
	output := filepath.Join(t.TempDir(), "candidate.flac")
	automaticInput := input.Clone()
	automaticInput.ManualCover.AuthorityMode = "automatic"
	automaticReceipt := *coverInput
	automaticReceipt.Mode = "automatic"
	prepared, err := (PublicationSimplePreparation{Commands: simplePreparationUnexpectedCommand{}, Metadata: metadata.Writer{}, MetadataReader: metadata.Reader{}, Validator: manualCoverObservationValidator{}, CoverInput: &automaticReceipt}).Prepare(ctx, automaticInput, inputPath, filepath.Join(t.TempDir(), "temporary"), output)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := (metadata.Reader{}).Read(ctx, output, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		t.Fatal(err)
	}
	if capture.Tags["LYRICS"][0] != lyrics || capture.Tags["TITLE"][0] != "Track" {
		t.Fatalf("tags changed: %#v", capture.Tags)
	}
	assets, err := ObservePublicationAssets(capture)
	if err != nil {
		t.Fatal(err)
	}
	convertedDigest := sha256.Sum256(thumbnail.Data)
	if assets.Cover.State != persistence.PublicationAssetEmbedded || assets.Cover.SHA256 != hex.EncodeToString(convertedDigest[:]) {
		t.Fatalf("cover = %+v", assets.Cover)
	}
	plan, err := planFirstPublicationCover(ctx, *coverInput)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Derivation != "ready" || plan.Original == nil || plan.Derivative == nil ||
		plan.Original.SHA256 != hex.EncodeToString(coverDigest[:]) ||
		plan.Derivative.SHA256 != assets.Cover.SHA256 || plan.Derivative.SHA256 == plan.Original.SHA256 ||
		plan.Derivative.MIME != assets.Cover.MIME || plan.Derivative.Size != *assets.Cover.SizeBytes {
		t.Fatalf("cover plan facts do not describe original authority and embedded CURRENT derivative: plan=%+v current=%+v", plan, assets.Cover)
	}
	failedReceipt := *coverInput
	failedReceipt.Bytes = []byte("not an image")
	failedSize := int64(len(failedReceipt.Bytes))
	failedReceipt.Size = &failedSize
	failedDigest := sha256.Sum256(failedReceipt.Bytes)
	failedReceipt.SHA256 = failedDigest[:]
	failedReceipt.Derivative = persistence.PublicationCoverDerivative{State: persistence.PublicationCoverDerivativeUnusable}
	failedPlan, err := planFirstPublicationCover(ctx, failedReceipt)
	if err != nil || failedPlan.Derivation != "optional_failure" || failedPlan.Original == nil || failedPlan.Original.SHA256 != hex.EncodeToString(failedDigest[:]) || failedPlan.FailureReason == "" {
		t.Fatalf("conversion failure lost selected original or appeared absent: plan=%+v err=%v", failedPlan, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := planFirstPublicationCover(cancelled, *coverInput); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cover planning error = %v, want context cancellation", err)
	}
	basePreview := FirstPublicationPreview{ContextDigest: "base"}
	if err := foldFirstPublicationCoverPlanDigest(&basePreview, plan); err != nil {
		t.Fatal(err)
	}
	authorityChanged := plan
	authorityChanged.AuthorityRevision++
	authorityPreview := FirstPublicationPreview{ContextDigest: "base"}
	if err := foldFirstPublicationCoverPlanDigest(&authorityPreview, authorityChanged); err != nil {
		t.Fatal(err)
	}
	derivativeChanged := plan
	derivativeChanged.Derivative = &FirstPublicationCoverFacts{SHA256: "different", MIME: plan.Derivative.MIME, Size: plan.Derivative.Size}
	derivativePreview := FirstPublicationPreview{ContextDigest: "base"}
	if err := foldFirstPublicationCoverPlanDigest(&derivativePreview, derivativeChanged); err != nil {
		t.Fatal(err)
	}
	if basePreview.ContextDigest == authorityPreview.ContextDigest || basePreview.ContextDigest == derivativePreview.ContextDigest {
		t.Fatal("cover plan digest did not bind authority and derivative facts")
	}
	if prepared.CoverEmbedding == nil || prepared.CoverEmbedding.Outcome != "verified" || prepared.CoverEmbedding.RequestedGeneration != generation {
		t.Fatalf("cover projection = %+v", prepared.CoverEmbedding)
	}
	if prepared.CoverEmbedding.Version != persistence.PublicationCoverEmbeddingDerivativeProjectionVersion ||
		prepared.CoverEmbedding.RequestedSHA256 != hex.EncodeToString(coverDigest[:]) ||
		prepared.CoverEmbedding.EmbeddedSHA256 != hex.EncodeToString(convertedDigest[:]) ||
		prepared.CoverEmbedding.EmbeddedMIME != "image/png" || prepared.CoverEmbedding.EmbeddedSize == nil || *prepared.CoverEmbedding.EmbeddedSize != int64(len(thumbnail.Data)) {
		t.Fatalf("original authority and embedded derivative identities were not kept separate: %+v", prepared.CoverEmbedding)
	}
	actual := mustRead(t, output)
	if !bytes.Equal(simpleCoverFLACFrames(t, actual), simpleCoverFLACFrames(t, mustRead(t, inputPath))) {
		t.Fatal("native rewrite changed encoded audio frames")
	}
	faultOutput := filepath.Join(t.TempDir(), "fault-candidate.flac")
	faultWriter := manualCoverFaultWriter{}
	_, err = (PublicationSimplePreparation{Commands: simplePreparationUnexpectedCommand{}, Metadata: faultWriter, MetadataReader: metadata.Reader{}, Validator: manualCoverObservationValidator{}, CoverInput: coverInput}).Prepare(ctx, input, inputPath, filepath.Join(t.TempDir(), "fault-temp"), faultOutput)
	if err != nil {
		t.Fatal(err)
	}
	faultCapture, err := (metadata.Reader{}).Read(ctx, faultOutput, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		t.Fatal(err)
	}
	faultAssets, err := ObservePublicationAssets(faultCapture)
	if err != nil {
		t.Fatal(err)
	}
	baselineDigest := sha256.Sum256(imageA)
	if faultAssets.Cover.State != persistence.PublicationAssetEmbedded || faultAssets.Cover.SHA256 != hex.EncodeToString(baselineDigest[:]) || faultCapture.Tags["LYRICS"][0] != lyrics {
		t.Fatalf("failed optional cover did not restore baseline artwork/tags: %+v %#v", faultAssets.Cover, faultCapture.Tags)
	}
	if faultAssets.Cover.MIME != "image/png" || faultAssets.Cover.SizeBytes == nil || *faultAssets.Cover.SizeBytes != int64(len(imageA)) ||
		faultCapture.CoverInspection.Cover == nil || !bytes.Equal(faultCapture.CoverInspection.Cover.Data, imageA) || !equalTags(faultCapture.Tags, tags) {
		t.Fatalf("restored CURRENT artwork bytes or metadata changed: %+v %#v", faultAssets.Cover, faultCapture.Tags)
	}
	if !bytes.Equal(mustRead(t, faultOutput), mustRead(t, inputPath)) {
		t.Fatal("optional-cover failure changed the legacy CURRENT file, including encoded audio")
	}
	legacyReceipt := *coverInput
	legacyReceipt.Bytes, legacyReceipt.SHA256 = imageA, baselineDigest[:]
	legacyReceipt.Derivative = persistence.PublicationCoverDerivative{State: persistence.PublicationCoverDerivativeUnusable}
	legacyOutput := filepath.Join(t.TempDir(), "oversized-receipt.flac")
	unusedWriter := &manualCoverOnlyWriter{}
	legacyResult, err := (PublicationSimplePreparation{Commands: simplePreparationUnexpectedCommand{}, Metadata: unusedWriter, MetadataReader: metadata.Reader{}, Validator: manualCoverObservationValidator{}, CoverInput: &legacyReceipt}).Prepare(ctx, input, inputPath, filepath.Join(t.TempDir(), "oversized-receipt-temp"), legacyOutput)
	if err != nil || unusedWriter.calls != 0 || legacyResult.CoverEmbedding == nil || legacyResult.CoverEmbedding.Outcome != "write_failed" || legacyResult.CoverEmbedding.WarningCode != "cover_write_failed" {
		t.Fatalf("legacy oversized request blocked preparation instead of producing an optional warning: %+v calls=%d err=%v", legacyResult.CoverEmbedding, unusedWriter.calls, err)
	}
	if !bytes.Equal(mustRead(t, legacyOutput), mustRead(t, inputPath)) {
		t.Fatal("oversized receipt changed CURRENT instead of preserving its complete baseline")
	}
}

func oversizedBaselineCoverPNG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	imageData := image.NewRGBA(image.Rect(0, 0, 10001, 1))
	for x := 0; x < 10001; x++ {
		imageData.SetRGBA(x, 0, color.RGBA{R: 255, A: 255})
	}
	if err := png.Encode(&encoded, imageData); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

type manualCoverOnlyWriter struct {
	metadata.Writer
	calls int
}

type manualCoverFaultWriter struct{ metadata.Writer }

func (writer manualCoverFaultWriter) WriteCoverOnly(ctx context.Context, path string, cover *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	result, err := writer.Writer.WriteCoverOnly(ctx, path, cover)
	if err == nil {
		result.CoverStatus = metadata.OptionalCoverMismatch
	}
	return result, err
}

func (writer *manualCoverOnlyWriter) WriteCoverOnly(context.Context, string, *metadata.Cover) (metadata.OptionalAssetsWriteResult, error) {
	writer.calls++
	return metadata.OptionalAssetsWriteResult{}, nil
}

type manualCoverObservationValidator struct{}

func (manualCoverObservationValidator) Validate(ctx context.Context, path string, input persistence.PublicationInputs) (PublicationStageObservation, error) {
	capture, err := (metadata.Reader{}).Read(ctx, path, metadata.ReadRequest{CoverInspection: true})
	if err != nil {
		return PublicationStageObservation{}, err
	}
	assets, err := ObservePublicationAssets(capture)
	if err != nil {
		return PublicationStageObservation{}, err
	}
	return PublicationStageObservation{
		Audio:    json.RawMessage(`{"version":1,"facts":{"stream_index":0,"codec":"flac","lossless":true,"container":"flac","supported_source_container":true}}`),
		Metadata: manualCoverJSON(persistence.PublicationCommitMetadata{Version: 1, Tags: capture.Tags}), Assets: manualCoverJSON(assets), QualityPolicyVersion: publication.QualityPolicyVersion,
		SHA256: func() string { b, _ := os.ReadFile(path); sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }(),
	}, nil
}

func manualCoverJSON(value any) json.RawMessage { data, _ := json.Marshal(value); return data }

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
