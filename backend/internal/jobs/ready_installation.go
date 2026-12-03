package jobs

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
)

// confirmReadyInstallation confirms a persisted ready installation without
// executing its managed binaries. Installation and recovery before readiness
// still verify fresh executable output through Lifecycle.
func confirmReadyInstallation(ctx context.Context, lifecycle *tools.Lifecycle, root string, installation *persistence.ToolInstallation, goos string) (tools.VerificationResult, error) {
	var evidence map[string]string
	if err := json.Unmarshal(installation.ExecutableVerificationOutput, &evidence); err != nil {
		return tools.VerificationResult{}, fmt.Errorf("decode managed installation confirmation: %w", err)
	}
	return lifecycle.ConfirmReadyInstallation(ctx, root, tools.ReadyInstallation{
		PackageKind:     tools.PackageKind(installation.PackageKind),
		ReleaseIdentity: installation.ReleaseIdentity,
		RelativePath:    installation.RelativePath,
		Version:         installation.Version,
		GOOS:            goos,
		Evidence:        evidence,
	})
}
