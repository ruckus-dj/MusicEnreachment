package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
)

// CheckFileTransport verifies that this managed ffprobe supports descriptor
// input and backward seeking, using only a generated temporary WAV witness.
func (p *FFProbe) CheckFileTransport(ctx context.Context, startBaseline technicalStarter) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, err := os.MkdirTemp("", "melotrove-ffprobe-transport-")
	if err != nil {
		return fmt.Errorf("create ffprobe transport witness directory: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(directory); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove ffprobe transport witness directory: %w", cleanupErr))
		}
	}()

	path := filepath.Join(directory, "seek-witness.wav")
	if err := writeSeekWitness(ctx, path); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open ffprobe transport witness: %w", err)
	}
	witness := &borrowedFixture{file: file}
	defer func() {
		if closeErr := witness.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close ffprobe transport witness: %w", closeErr))
		}
	}()

	packets, err := p.probeTransportPackets(ctx, witness)
	if err != nil {
		return fmt.Errorf("check ffprobe descriptor transport: %w", err)
	}
	baseline, err := p.probePacketSeekWitness(ctx, path, startBaseline)
	if err != nil {
		return fmt.Errorf("check ffprobe witness pathname baseline: %w", err)
	}
	if !bytes.Equal(baseline, packets) {
		return errors.New("ffprobe descriptor seek differs from generated witness baseline")
	}
	return nil
}

const seekWitnessSampleRate = 48000

// writeSeekWitness creates ten seconds of deterministic mono PCM. At this rate
// the payload is substantially larger than ffprobe's input buffering, allowing
// a meaningful seek to 8 seconds followed by a seek back to zero.
func writeSeekWitness(ctx context.Context, path string) error {
	const durationSeconds = 10
	const channels = 1
	const bitsPerSample = 16
	dataSize := seekWitnessSampleRate * durationSeconds * channels * bitsPerSample / 8
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create ffprobe transport witness: %w", err)
	}
	writeErr := func() error {
		var header [44]byte
		copy(header[0:4], "RIFF")
		binary.LittleEndian.PutUint32(header[4:8], uint32(36+dataSize))
		copy(header[8:12], "WAVE")
		copy(header[12:16], "fmt ")
		binary.LittleEndian.PutUint32(header[16:20], 16)
		binary.LittleEndian.PutUint16(header[20:22], 1)
		binary.LittleEndian.PutUint16(header[22:24], channels)
		binary.LittleEndian.PutUint32(header[24:28], seekWitnessSampleRate)
		binary.LittleEndian.PutUint32(header[28:32], seekWitnessSampleRate*channels*bitsPerSample/8)
		binary.LittleEndian.PutUint16(header[32:34], channels*bitsPerSample/8)
		binary.LittleEndian.PutUint16(header[34:36], bitsPerSample)
		copy(header[36:40], "data")
		binary.LittleEndian.PutUint32(header[40:44], uint32(dataSize))
		if _, err := file.Write(header[:]); err != nil {
			return fmt.Errorf("write ffprobe transport witness header: %w", err)
		}
		const sampleCount = seekWitnessSampleRate * durationSeconds
		var samples [4096]byte
		for start := 0; start < sampleCount; {
			if err := ctx.Err(); err != nil {
				return err
			}
			count := min(len(samples)/2, sampleCount-start)
			for offset := 0; offset < count; offset++ {
				sample := int16(int32((uint32(start+offset)*7919)%60001) - 30000)
				binary.LittleEndian.PutUint16(samples[offset*2:], uint16(sample))
			}
			if _, err := file.Write(samples[:count*2]); err != nil {
				return fmt.Errorf("write ffprobe transport witness samples: %w", err)
			}
			start += count
		}
		return nil
	}()
	if closeErr := file.Close(); closeErr != nil {
		writeErr = errors.Join(writeErr, fmt.Errorf("close generated ffprobe transport witness: %w", closeErr))
	}
	if writeErr != nil {
		return writeErr
	}
	return nil
}

// probePacketSeekWitness runs the backward packet-seek witness against a
// generated test or capability witness pathname. It is never used for sources.
func (p *FFProbe) probePacketSeekWitness(ctx context.Context, absolutePath string, startBaseline technicalStarter) ([]byte, error) {
	if !filepath.IsAbs(absolutePath) {
		return nil, errors.New("source path must be an absolute path")
	}
	output, err := p.runTechnical(ctx, packetSeekPathArguments(absolutePath), startBaseline)
	if err != nil {
		return nil, err
	}
	if err := validatePacketSeek(output); err != nil {
		return nil, err
	}
	return output, nil
}

// ProbePacketSeekFile runs the same backward packet-seek request through a
// borrowed descriptor. Its subprocess lifecycle is contained within Borrow.
func (p *FFProbe) ProbePacketSeekFile(ctx context.Context, file sourcefs.RegularFile) ([]byte, error) {
	if file == nil {
		return nil, errors.New("ffprobe source file is required")
	}
	var output []byte
	err := file.Borrow(ctx, func(handle *os.File) error {
		var err error
		output, err = p.runFileTechnical(ctx, handle, packetSeekArguments())
		if err != nil {
			return err
		}
		return validatePacketSeek(output)
	})
	return output, err
}

func (p *FFProbe) probeTransportPackets(ctx context.Context, witness sourcefs.RegularFile) ([]byte, error) {
	if witness == nil {
		return nil, errors.New("ffprobe witness file is required")
	}

	err := witness.Borrow(ctx, func(handle *os.File) error {
		protocols, err := p.runFileTechnical(ctx, handle, []string{"-protocols"})
		if err != nil {
			return fmt.Errorf("list ffprobe protocols: %w", err)
		}
		if !slices.Contains(parseInputProtocols(protocols), "fd") {
			return errors.New("ffprobe does not advertise the fd input protocol")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p.ProbePacketSeekFile(ctx, witness)
}

func packetSeekArguments() []string {
	return packetSeekRequest([]string{"-protocol_whitelist", "fd", "-fd", fileTransportDescriptor()}, "fd:")
}

func packetSeekPathArguments(path string) []string {
	return packetSeekRequest([]string{"-protocol_whitelist", "file"}, path)
}

func packetSeekRequest(inputOptions []string, input string) []string {
	args := append([]string{"-v", "error"}, inputOptions...)
	return append(args, "-read_intervals", "8%+1,0%+1", "-show_packets", "-show_entries", "packet=pts_time,data_hash", "-show_data_hash", "sha256", "-of", "json", input)
}

func parseInputProtocols(output []byte) []string {
	text := strings.ReplaceAll(string(output), "\r\n", "\n")
	section := false
	var result []string
	for _, line := range strings.Split(text, "\n") {
		switch strings.TrimSpace(line) {
		case "Input:":
			section = true
			continue
		case "Output:":
			section = false
			continue
		}
		if section && strings.TrimSpace(line) != "" {
			result = append(result, strings.TrimSpace(line))
		}
	}
	return result
}

func validatePacketSeek(output []byte) error {
	var response struct {
		Packets []struct {
			PTS  string `json:"pts_time"`
			Hash string `json:"data_hash"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(output, &response); err != nil {
		return fmt.Errorf("ffprobe returned malformed packet seek output: %w", err)
	}
	if len(response.Packets) < 2 {
		return errors.New("ffprobe witness seek returned fewer than two packets")
	}
	for _, packet := range response.Packets {
		if packet.PTS == "" || packet.Hash == "" {
			return errors.New("ffprobe witness seek returned a packet without timestamp or hash")
		}
		if !strings.HasPrefix(packet.Hash, "SHA256:") {
			return errors.New("ffprobe witness seek returned a packet without a SHA-256 hash")
		}
	}
	previous, err := strconv.ParseFloat(response.Packets[0].PTS, 64)
	if err != nil {
		return errors.New("ffprobe witness seek returned an invalid packet timestamp")
	}
	sawBackwardSeek := false
	for _, packet := range response.Packets[1:] {
		current, parseErr := strconv.ParseFloat(packet.PTS, 64)
		if parseErr != nil {
			return errors.New("ffprobe witness seek returned an invalid packet timestamp")
		}
		if current < previous {
			sawBackwardSeek = true
		}
		previous = current
	}
	if !sawBackwardSeek {
		return errors.New("ffprobe witness seek did not return packets in backward-seek order")
	}
	return nil
}
