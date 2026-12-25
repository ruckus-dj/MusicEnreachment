package persistence

import (
	"path/filepath"
	"testing"
)

func TestValidateOutputResetRoots(t *testing.T) {
	t.Parallel()
	root := filepath.VolumeName("C:/") + filepath.FromSlash("/music")
	tools := filepath.Join(root, "tools")
	work := filepath.Join(root, "work")
	output := filepath.Join(root, "output")

	if err := validateOutputResetRoots(tools, work, output, true); err != nil {
		t.Fatalf("disjoint roots: %v", err)
	}
	for _, test := range []struct {
		work, output, want string
	}{
		{work, filepath.Join(tools, "child"), "tools directory overlaps with output directory"},
		{work, filepath.Join(work, "child"), "output directory overlaps with work directory"},
		{filepath.Join(tools, "child"), output, "work directory overlaps with tools directory"},
	} {
		err := validateOutputResetRoots(tools, test.work, test.output, true)
		if err == nil || err.Error() != test.want {
			t.Errorf("work=%q output=%q: got %v, want %q", test.work, test.output, err, test.want)
		}
	}
}
