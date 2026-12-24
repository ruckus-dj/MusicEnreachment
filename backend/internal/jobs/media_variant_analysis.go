package jobs

import (
	"context"

	"github.com/ruckus/MusicEnreachment/backend/internal/domain"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

type variantAnalysisRepository interface {
	AcquireVariantAnalysis(context.Context, persistence.SourceStepClaim, int) (bool, error)
	ReuseSourceMetadata(context.Context, persistence.SourceStepClaim, int) (bool, error)
}

func variantClaim(fence persistence.SourceAnalysisArtifactFence, step persistence.SourceStepName) persistence.SourceStepClaim {
	return persistence.SourceStepClaim{WorkID: fence.WorkID, OperationID: fence.OperationID, OperationAttempt: fence.OperationAttempt, JobID: fence.JobID, Step: step}
}

// Select cached results after ownership changes and before starting any reader.
// Fingerprints survive tool upgrades. Only an explicit rerun bypasses them.
func reuseVariantStep(ctx context.Context, repo analysisWorkerRepository, claim persistence.SourceStepClaim, attempt int, digest domain.MediaVariantID, snapshot persistence.SourceAnalysisOperationSnapshot, rerun bool) (bool, error) {
	switch claim.Step {
	case persistence.SourceStepMetadata:
		return repo.ReuseSourceMetadata(ctx, claim, attempt)
	case persistence.SourceStepFingerprint:
		if rerun {
			return false, nil
		}
		if _, hit, err := repo.LookupSourceFingerprint(ctx, digest); err != nil || !hit {
			return false, err
		}
		_, err := repo.ReuseSourceFingerprint(ctx, claim, attempt)
		return err == nil, err
	case persistence.SourceStepProbe:
		for _, tool := range snapshot.Tools {
			if tool.Executable != "ffprobe" || tool.VersionBanner == "" {
				continue
			}
			result, hit, err := repo.LookupSourceProbe(ctx, digest, tool.VersionBanner, persistence.SourceAnalysisPolicyVersion)
			if err != nil || !hit {
				return false, err
			}
			_, err = repo.ReuseSourceProbe(ctx, claim, attempt, result.ID, tool.VersionBanner, persistence.SourceAnalysisPolicyVersion)
			return err == nil, err
		}
	}
	return false, nil
}
