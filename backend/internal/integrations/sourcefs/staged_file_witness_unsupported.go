//go:build !linux && !darwin && !windows

package sourcefs

func stagedFileWitness(uintptr) (StagedFileWitness, error) {
	return StagedFileWitness{}, ErrStagedWitnessUnavailable
}
