package sourcefs

import "golang.org/x/sys/unix"

func stagedFileWitness(fd uintptr) (StagedFileWitness, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(fd), &stat); err != nil {
		return StagedFileWitness{}, err
	}
	return StagedFileWitness{
		Platform: "darwin", Volume: uint64(uint32(stat.Dev)), FileID: stat.Ino,
		BornSec: stat.Btim.Sec, BornNsec: uint32(stat.Btim.Nsec),
	}, nil
}
