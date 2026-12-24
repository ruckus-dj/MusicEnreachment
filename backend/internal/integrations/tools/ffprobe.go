package tools

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"
)

const (
	// probeTimeout bounds one ffprobe invocation so a hung probe cannot stall a scan.
	probeTimeout = 120 * time.Second
	// maxProbeOutputBytes caps the JSON response a probe holds in memory.
	maxProbeOutputBytes = 1 << 20
)

// FFProbe reads media metadata from borrowed files with a managed ffprobe
// executable. The caller supplies the absolute path of the active managed
// installation; ffprobe is never resolved from PATH.
type FFProbe struct {
	executable string
	timeout    time.Duration
	fileTech   fileTechnicalStarter
	runner     *LimitedRunner
}

func NewFFProbe(executable string) (*FFProbe, error) {
	if !filepath.IsAbs(executable) {
		return nil, fmt.Errorf("ffprobe executable must be an absolute path")
	}
	return &FFProbe{
		executable: executable,
		timeout:    probeTimeout,
		fileTech:   startFileTechnicalProcess,
		runner:     defaultHeavySubprocessRunner,
	}, nil
}

type boundedRead struct {
	data     []byte
	overflow bool
	err      error
}

// readBounded buffers at most limit+1 bytes so it can tell a response of
// exactly limit bytes from an oversized one.
func readBounded(reader io.Reader, limit int64) boundedRead {
	buffer := bytes.NewBuffer(make([]byte, 0, 4096))
	read, err := io.CopyN(buffer, reader, limit+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return boundedRead{err: err}
	}
	if read > limit {
		return boundedRead{data: buffer.Bytes()[:limit], overflow: true}
	}
	return boundedRead{data: buffer.Bytes()}
}
