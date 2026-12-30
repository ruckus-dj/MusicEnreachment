package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
	"time"

	"github.com/ruckus/MusicEnreachment/backend/internal/deliverydiagnostic"
	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type SourceAnalysisStep string

const (
	SourceAnalysisProbeStep       SourceAnalysisStep = "probe"
	SourceAnalysisFingerprintStep SourceAnalysisStep = "fingerprint"
	SourceAnalysisMetadataStep    SourceAnalysisStep = "metadata"
)

type SourceAnalysisTarget uint8

const (
	SourceAnalysisTargetSHA256 SourceAnalysisTarget = 1 << iota
	SourceAnalysisTargetProbe
	SourceAnalysisTargetFingerprint
	SourceAnalysisTargetMetadata
)

// SourceAnalysisPreparerHold acquires a persistence hold immediately before a
// pinned tool is used. The returned function releases it after execution.
type SourceAnalysisPreparerHold func(context.Context, SourceAnalysisStep) (func(), error)

type SourceAnalysisProbe interface {
	ProbeMediaFile(context.Context, sourcefs.RegularFile) ([]byte, error)
}

// SourceAnalysisFingerprinter analyzes a source file. Tool verification,
// including the fpcalc -version invocation, belongs to Setup; analysis only
// records the Setup-persisted version as provenance.
type SourceAnalysisFingerprinter interface {
	Fingerprint(context.Context, string) (tools.FPCalcResult, error)
}

type SourceAnalysisMetadataReader interface {
	Read(context.Context, string, metadata.ReadRequest) (metadata.Capture, error)
}

// SourceAnalysisCacheLookup resolves the independently reusable results for one
// content digest. Returned persistence models are preserved as provenance.
type SourceAnalysisCacheLookup interface {
	LookupSourceProbe(context.Context, domain.MediaVariantID, string, int) (*persistence.MediaProbeResult, bool, error)
	LookupSourceFingerprint(context.Context, domain.MediaVariantID) (*persistence.SourceFingerprintResult, bool, error)
}

type SourceAnalysisOutcomeState string

const (
	SourceAnalysisNotRequested SourceAnalysisOutcomeState = "not_requested"
	SourceAnalysisSucceeded    SourceAnalysisOutcomeState = "succeeded"
	SourceAnalysisCacheHit     SourceAnalysisOutcomeState = "cache_hit"
	SourceAnalysisFailed       SourceAnalysisOutcomeState = "failed"
	SourceAnalysisDeferred     SourceAnalysisOutcomeState = "deferred"
)

type SourceAnalysisStepOutcome struct {
	State      SourceAnalysisOutcomeState
	SafeError  string
	Diagnostic deliverydiagnostic.Facts
}

type SourceAnalysisSHA256Outcome struct {
	SourceAnalysisStepOutcome
	Digest domain.MediaVariantID
}

type SourceAnalysisProbeOutcome struct {
	SourceAnalysisStepOutcome
	RawJSON          json.RawMessage
	AudioStreamCount int
	MatchEligible    bool
	Result           *persistence.MediaProbeResult
}

type SourceAnalysisFingerprintOutcome struct {
	SourceAnalysisStepOutcome
	Result *persistence.SourceFingerprintResult
}

type SourceAnalysisMetadataOutcome struct {
	SourceAnalysisStepOutcome
	Capture *metadata.Capture
}

type SourceAnalysisPreparation struct {
	SHA256      SourceAnalysisSHA256Outcome
	Probe       SourceAnalysisProbeOutcome
	Fingerprint SourceAnalysisFingerprintOutcome
	Metadata    SourceAnalysisMetadataOutcome
}

type SourceAnalysisPrepareRequest struct {
	File       sourcefs.RegularFile
	ServerPath string
	Targets    SourceAnalysisTarget
	// ExistingSHA256 is used for lookups only when SHA256 itself is not targeted.
	ExistingSHA256 *domain.MediaVariantID
	// BypassFingerprintCache is the explicit rerun override for a fingerprint target.
	BypassFingerprintCache bool
}

type SourceAnalysisPreparing interface {
	Prepare(context.Context, SourceAnalysisPrepareRequest) SourceAnalysisPreparation
}

type SourceAnalysisPreparerConfig struct {
	ProbeExecutable string
	// FFProbeVersion is the verified banner for the pinned ffprobe selection.
	FFProbeVersion   string
	AnalysisPolicy   int
	ProbeResult      persistence.MediaProbeResult
	FPCalcExecutable string
	// FPCalcVersion is the Setup-persisted version selection. New fingerprint
	// results record it as provenance; analysis never re-runs tool verification.
	FPCalcVersion        tools.FPCalcVersion
	FingerprintResult    persistence.SourceFingerprintResult
	ProbeFactory         func(string) (SourceAnalysisProbe, error)
	FingerprinterFactory func(string) (SourceAnalysisFingerprinter, error)
	MetadataReader       SourceAnalysisMetadataReader
	Cache                SourceAnalysisCacheLookup
	Hold                 SourceAnalysisPreparerHold
}

// SourceAnalysisPreparer prepares only explicitly requested steps. Cache reads
// happen before any runner starts so a hit suppresses the corresponding tool.
type SourceAnalysisPreparer struct {
	config SourceAnalysisPreparerConfig
}

func NewSourceAnalysisPreparer(config SourceAnalysisPreparerConfig) *SourceAnalysisPreparer {
	if config.ProbeFactory == nil {
		config.ProbeFactory = func(path string) (SourceAnalysisProbe, error) { return tools.NewFFProbe(path) }
	}
	if config.FingerprinterFactory == nil {
		config.FingerprinterFactory = func(path string) (SourceAnalysisFingerprinter, error) { return tools.NewFPCalc(path) }
	}
	return &SourceAnalysisPreparer{config: config}
}

func (preparer *SourceAnalysisPreparer) Prepare(ctx context.Context, request SourceAnalysisPrepareRequest) SourceAnalysisPreparation {
	result := SourceAnalysisPreparation{
		SHA256:      SourceAnalysisSHA256Outcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisNotRequested}},
		Probe:       SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisNotRequested}},
		Fingerprint: SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisNotRequested}},
		Metadata:    SourceAnalysisMetadataOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisNotRequested}},
	}
	if request.Targets&SourceAnalysisTargetSHA256 != 0 {
		digest, err := sourcefs.SHA256(ctx, request.File)
		if err != nil {
			result.SHA256 = failedSHA256(err)
			return result
		}
		result.SHA256 = SourceAnalysisSHA256Outcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisSucceeded}, Digest: digest}
	}
	digest, hasDigest := preparationDigest(request, result.SHA256)

	probeCache := cacheProbeResult{}
	if request.Targets&SourceAnalysisTargetProbe != 0 && hasDigest && preparer.config.Cache != nil && preparer.config.FFProbeVersion != "" && preparer.config.AnalysisPolicy > 0 {
		cached, hit, err := preparer.config.Cache.LookupSourceProbe(ctx, digest, preparer.config.FFProbeVersion, preparer.config.AnalysisPolicy)
		if err != nil {
			failure := failedAnalysisStep(safeProbeCacheError(err), err, "database_error", deliverydiagnostic.RoleSource)
			probeCache.failed = &failure
		} else if hit {
			if cached == nil || cached.FFProbeVersion == nil || *cached.FFProbeVersion != preparer.config.FFProbeVersion || cached.AnalysisPolicyVersion == nil || *cached.AnalysisPolicyVersion != preparer.config.AnalysisPolicy {
				failure := failedAnalysisStep("source technical-result cache returned invalid provenance", nil, "invalid_response", deliverydiagnostic.RoleSource)
				probeCache.failed = &failure
			} else {
				probeCache.result = cached
			}
		}
	}
	fingerprintCache := cacheFingerprintResult{}
	if request.Targets&SourceAnalysisTargetFingerprint != 0 && hasDigest && preparer.config.Cache != nil && !request.BypassFingerprintCache {
		cached, hit, err := preparer.config.Cache.LookupSourceFingerprint(ctx, digest)
		if err != nil {
			failure := failedAnalysisStep(safeFingerprintCacheError(err), err, "database_error", deliverydiagnostic.RoleSource)
			fingerprintCache.failed = &failure
		} else if hit {
			if cached == nil || !bytes.Equal(cached.SourceSHA256, digest[:]) || cached.FPCalcVersion == "" || cached.Fingerprint == "" || cached.VersionBanner == "" || cached.AlgorithmNamespace == "" {
				failure := failedAnalysisStep("source fingerprint cache returned invalid provenance", nil, "invalid_response", deliverydiagnostic.RoleSource)
				fingerprintCache.failed = &failure
			} else {
				fingerprintCache.result = cached
			}
		}
	}

	type probeResult struct{ outcome SourceAnalysisProbeOutcome }
	type fingerprintResult struct {
		outcome SourceAnalysisFingerprintOutcome
	}
	var probeChannel chan probeResult
	var fingerprintChannel chan fingerprintResult
	type metadataResult struct{ outcome SourceAnalysisMetadataOutcome }
	var metadataChannel chan metadataResult
	if request.Targets&SourceAnalysisTargetProbe != 0 {
		probeChannel = make(chan probeResult, 1)
		go func() { probeChannel <- probeResult{preparer.runProbe(ctx, request.File, probeCache)} }()
	}
	if request.Targets&SourceAnalysisTargetFingerprint != 0 {
		fingerprintChannel = make(chan fingerprintResult, 1)
		go func() {
			fingerprintChannel <- fingerprintResult{preparer.runFingerprint(ctx, request.ServerPath, request.BypassFingerprintCache, fingerprintCache)}
		}()
	}
	if request.Targets&SourceAnalysisTargetMetadata != 0 {
		metadataChannel = make(chan metadataResult, 1)
		go func() {
			reader := preparer.config.MetadataReader
			if reader == nil {
				reader = metadata.Reader{}
			}
			// The metadata step requests exactly the optional work its contract
			// needs. Whether the step runs at all stays with the caller's target
			// mask; no stage, provider, or tool default is applied here.
			capture, err := reader.Read(ctx, request.ServerPath, metadata.ReadRequest{Properties: true, CoverInspection: true, LimitSourceCover: true})
			if err != nil {
				failure := failedAnalysisStep("source metadata could not be read", err, "", deliverydiagnostic.RoleSourceFile)
				metadataChannel <- metadataResult{outcome: SourceAnalysisMetadataOutcome{SourceAnalysisStepOutcome: failure}}
				return
			}
			metadataChannel <- metadataResult{outcome: SourceAnalysisMetadataOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisSucceeded}, Capture: &capture}}
		}()
	}
	if probeChannel != nil {
		result.Probe = (<-probeChannel).outcome
	}
	if fingerprintChannel != nil {
		result.Fingerprint = (<-fingerprintChannel).outcome
	}
	if metadataChannel != nil {
		result.Metadata = (<-metadataChannel).outcome
	}
	return result
}

type cacheProbeResult struct {
	result *persistence.MediaProbeResult
	failed *SourceAnalysisStepOutcome
}
type cacheFingerprintResult struct {
	result *persistence.SourceFingerprintResult
	failed *SourceAnalysisStepOutcome
}

func (preparer *SourceAnalysisPreparer) runProbe(ctx context.Context, file sourcefs.RegularFile, cached cacheProbeResult) SourceAnalysisProbeOutcome {
	if cached.failed != nil {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: *cached.failed}
	}
	if cached.result != nil {
		count := 0
		if cached.result.AudioStreamCount != nil {
			count = *cached.result.AudioStreamCount
		} else {
			var err error
			count, err = countAudioStreams(cached.result.FFProbeJSON)
			if err != nil {
				return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("cached technical result has invalid audio-stream metadata", err, "invalid_response", deliverydiagnostic.RoleSource)}
			}
		}
		return SourceAnalysisProbeOutcome{
			SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisCacheHit},
			RawJSON:                   append(json.RawMessage(nil), cached.result.FFProbeJSON...), AudioStreamCount: count,
			MatchEligible: count == 1, Result: cached.result,
		}
	}
	if preparer.config.FFProbeVersion == "" || preparer.config.AnalysisPolicy < 1 {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("verified ffprobe provenance is unavailable", nil, "dependency_pending", deliverydiagnostic.RoleTool)}
	}
	release, err := preparer.acquireHold(ctx, SourceAnalysisProbeStep)
	if err != nil {
		if errors.Is(err, persistence.ErrToolsRootMoveActive) {
			return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisDeferred}}
		}
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep(safeHoldError(err), err, "", deliverydiagnostic.RoleTool)}
	}
	if release != nil {
		defer release()
	}
	probe, err := preparer.config.ProbeFactory(preparer.config.ProbeExecutable)
	if err != nil {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("managed ffprobe is unavailable", err, "", deliverydiagnostic.RoleTool)}
	}
	raw, err := probe.ProbeMediaFile(ctx, file)
	if err != nil {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep(safeProbeError(err), err, "", deliverydiagnostic.RoleTool)}
	}
	analysis, err := ParseSourceTechnicalAnalysis(raw)
	if err != nil {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("managed ffprobe returned invalid technical metadata", err, "invalid_response", deliverydiagnostic.RoleTool)}
	}
	count := len(analysis.Streams)
	observedTags, err := json.Marshal(analysis.Tags)
	if err != nil {
		return SourceAnalysisProbeOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("managed ffprobe returned invalid technical metadata", err, "encode_failed", deliverydiagnostic.RoleSource)}
	}
	completed := preparer.config.ProbeResult
	version := preparer.config.FFProbeVersion
	completed.FFProbeVersion = &version
	policy := preparer.config.AnalysisPolicy
	completed.AnalysisPolicyVersion = &policy
	completed.FFProbeJSON = append(json.RawMessage(nil), raw...)
	completed.AudioStreamCount = &count
	completed.ObservedTags = observedTags
	inspectedAt := time.Now().UTC()
	completed.InspectedAt = &inspectedAt
	return SourceAnalysisProbeOutcome{
		SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisSucceeded},
		RawJSON:                   append(json.RawMessage(nil), raw...), AudioStreamCount: count, MatchEligible: count == 1,
		Result: &completed,
	}
}

func (preparer *SourceAnalysisPreparer) runFingerprint(ctx context.Context, serverPath string, bypassCache bool, cached cacheFingerprintResult) SourceAnalysisFingerprintOutcome {
	if cached.failed != nil {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: *cached.failed}
	}
	if !bypassCache && cached.result != nil {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisCacheHit}, Result: cached.result}
	}
	if serverPath == "" {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("server source path is unavailable for fingerprint analysis", nil, "invalid_input", deliverydiagnostic.RoleSourceFile)}
	}
	if preparer.config.FPCalcVersion.Version == "" || preparer.config.FPCalcVersion.Banner == "" {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("verified fpcalc provenance is unavailable", nil, "dependency_pending", deliverydiagnostic.RoleTool)}
	}
	release, err := preparer.acquireHold(ctx, SourceAnalysisFingerprintStep)
	if err != nil {
		if errors.Is(err, persistence.ErrToolsRootMoveActive) {
			return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisDeferred}}
		}
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: failedAnalysisStep(safeHoldError(err), err, "", deliverydiagnostic.RoleTool)}
	}
	if release != nil {
		defer release()
	}
	fingerprinter, err := preparer.config.FingerprinterFactory(preparer.config.FPCalcExecutable)
	if err != nil {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: failedAnalysisStep("managed fpcalc is unavailable", err, "", deliverydiagnostic.RoleTool)}
	}
	calculated, err := fingerprinter.Fingerprint(ctx, serverPath)
	if err != nil {
		return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: failedAnalysisStep(safeFingerprintError(err), err, "", deliverydiagnostic.RoleTool)}
	}
	completed := preparer.config.FingerprintResult
	completed.FPCalcVersion = preparer.config.FPCalcVersion.Version
	completed.VersionBanner = preparer.config.FPCalcVersion.Banner
	completed.AlgorithmID = int16(calculated.Algorithm)
	completed.Fingerprint = calculated.Fingerprint
	completed.ReportedDuration = calculated.Duration
	completed.CalculatedAt = time.Now().UTC()
	return SourceAnalysisFingerprintOutcome{SourceAnalysisStepOutcome: SourceAnalysisStepOutcome{State: SourceAnalysisSucceeded}, Result: &completed}
}

func (preparer *SourceAnalysisPreparer) acquireHold(ctx context.Context, step SourceAnalysisStep) (func(), error) {
	if preparer.config.Hold == nil {
		return nil, nil
	}
	return preparer.config.Hold(ctx, step)
}

func preparationDigest(request SourceAnalysisPrepareRequest, hashed SourceAnalysisSHA256Outcome) (domain.MediaVariantID, bool) {
	if hashed.State == SourceAnalysisSucceeded {
		return hashed.Digest, true
	}
	if request.ExistingSHA256 != nil {
		return *request.ExistingSHA256, true
	}
	return domain.MediaVariantID{}, false
}

func failedSHA256(err error) SourceAnalysisSHA256Outcome {
	message := "source content digest could not be read"
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		message = "source content digest calculation was canceled"
	}
	return SourceAnalysisSHA256Outcome{SourceAnalysisStepOutcome: failedAnalysisStep(message, err, "", deliverydiagnostic.RoleSourceFile)}
}

func failedAnalysisStep(message string, err error, fallback string, role deliverydiagnostic.Role) SourceAnalysisStepOutcome {
	facts := deliverydiagnostic.FactsOf(err)
	facts.FillMissing(deliverydiagnostic.Facts{
		Role: role, SQLState: deliverydiagnostic.SQLStateOf(err), OSCode: deliverydiagnostic.OSCodeOf(err),
		DatabaseAction: deliverydiagnostic.DatabaseActionOf(err),
	})
	if facts.Reason == "" {
		switch {
		case errors.Is(err, context.Canceled):
			facts.Reason = "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			facts.Reason = "deadline_exceeded"
		case errors.Is(err, fs.ErrPermission):
			facts.Reason = deliverydiagnostic.ReasonPermissionDenied
			facts.NextStep = deliverydiagnostic.NextCheckPermissions
		case deliverydiagnostic.IsContentionSQLState(facts.SQLState):
			facts.Reason = "database_contention"
		case facts.SQLState != "":
			facts.Reason = "database_error"
		case deliverydiagnostic.HasInputChange(err):
			facts.Reason = "inputs_changed"
		case errors.Is(err, persistence.ErrSourceAnalysisStale):
			facts.Reason = "reason_unknown"
		case errors.Is(err, fs.ErrNotExist), facts.OSCode != 0:
			facts.Reason = "filesystem_error"
		default:
			facts.Reason = fallback
		}
	}
	return SourceAnalysisStepOutcome{State: SourceAnalysisFailed, SafeError: message, Diagnostic: facts.Safe()}
}

func safeProbeCacheError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "source technical-result lookup was canceled"
	}
	return "source technical-result cache could not be read"
}

func safeFingerprintCacheError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "source fingerprint lookup was canceled"
	}
	return "source fingerprint cache could not be read"
}

func safeHoldError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "source analysis was canceled before tool execution"
	}
	return "source analysis could not acquire its execution hold"
}

func safeProbeError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "source technical analysis was canceled"
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return "managed ffprobe is unavailable"
	}
	return "managed ffprobe could not analyze the source file"
}

func safeFingerprintError(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "source fingerprint analysis was canceled"
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		return "managed fpcalc is unavailable"
	}
	return "managed fpcalc could not analyze the source file"
}

func countAudioStreams(raw []byte) (int, error) {
	var response struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
	}
	if len(strings.TrimSpace(string(raw))) == 0 || json.Unmarshal(raw, &response) != nil || response.Streams == nil {
		return 0, errors.New("invalid technical probe output")
	}
	count := 0
	for _, stream := range response.Streams {
		if stream.CodecType == "audio" {
			count++
		}
	}
	return count, nil
}

var _ SourceAnalysisPreparing = (*SourceAnalysisPreparer)(nil)
