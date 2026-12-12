package sourcefs

import "golang.org/x/sys/windows"

func stagedFileWitness(fd uintptr) (StagedFileWitness, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(fd), &info); err != nil {
		return StagedFileWitness{}, err
	}
	if info.CreationTime.HighDateTime == 0 && info.CreationTime.LowDateTime == 0 {
		return StagedFileWitness{}, ErrStagedWitnessUnavailable
	}
	// Use a positive Windows-epoch tuple, so pre-1970 timestamps remain valid.
	ticks := (uint64(info.CreationTime.HighDateTime) << 32) | uint64(info.CreationTime.LowDateTime)
	return StagedFileWitness{
		Platform: "windows", Volume: uint64(info.VolumeSerialNumber), FileID: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
		BornSec: int64(ticks / 10_000_000), BornNsec: uint32(ticks%10_000_000) * 100,
	}, nil
}
