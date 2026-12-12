package sourcefs

import (
	"errors"
	"os"
	"runtime"
)

// ErrStagedWitnessUnavailable means the filesystem cannot establish a durable
// identity for the open file. It must not be used to authorize a later unlink.
var ErrStagedWitnessUnavailable = errors.New("sourcefs: staged file identity is unavailable")

// StagedFileWitness identifies an exclusively created staged file across
// attempts. Birth time prevents a recycled file ID from authorizing deletion.
// No pathname or mutable file contents are part of the witness.
type StagedFileWitness struct {
	Platform string `json:"platform"`
	Volume   uint64 `json:"volume"`
	FileID   uint64 `json:"file_id"`
	BornSec  int64  `json:"born_sec"`
	BornNsec uint32 `json:"born_nsec"`
}

func (w StagedFileWitness) Valid() bool {
	return (w.Platform == "linux" || w.Platform == "darwin" || w.Platform == "windows") &&
		w.FileID != 0 && (w.BornSec != 0 || w.BornNsec != 0) && w.BornNsec < 1_000_000_000
}

func ReadStagedFileWitness(file *os.File) (StagedFileWitness, error) {
	if file == nil {
		return StagedFileWitness{}, ErrStagedWitnessUnavailable
	}
	witness, err := stagedFileWitness(file.Fd())
	runtime.KeepAlive(file)
	if err != nil {
		return StagedFileWitness{}, err
	}
	if !witness.Valid() {
		return StagedFileWitness{}, ErrStagedWitnessUnavailable
	}
	return witness, nil
}
