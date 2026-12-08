//go:build integration

package service

import "github.com/ruckus/MusicEnreachment/backend/internal/settings"

func SetOutputDirectoryProbeForTest(reset *OutputReset, probe func(string, bool) (settings.FilesystemSemantics, error)) {
	reset.probeOutput = probe
}
