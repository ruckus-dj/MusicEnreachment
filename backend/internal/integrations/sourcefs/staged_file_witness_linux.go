package sourcefs

import (
	"errors"

	"golang.org/x/sys/unix"
)

func stagedFileWitness(fd uintptr) (StagedFileWitness, error) {
	var stat unix.Statx_t
	mask := unix.STATX_BTIME | unix.STATX_INO
	err := unix.Statx(int(fd), "", unix.AT_EMPTY_PATH, mask, &stat)
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.EPERM) || (err == nil && stat.Mask&uint32(mask) != uint32(mask)) {
		return StagedFileWitness{}, ErrStagedWitnessUnavailable
	}
	if err != nil {
		return StagedFileWitness{}, err
	}
	return StagedFileWitness{
		Platform: "linux", Volume: uint64(stat.Dev_major)<<32 | uint64(stat.Dev_minor), FileID: stat.Ino,
		BornSec: stat.Btime.Sec, BornNsec: stat.Btime.Nsec,
	}, nil
}
