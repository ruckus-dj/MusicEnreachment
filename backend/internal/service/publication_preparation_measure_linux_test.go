//go:build measurement

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/metadata"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/sourcefs"
	"github.com/ruckus/MusicEnreachment/backend/internal/integrations/tools"
	"github.com/ruckus/MusicEnreachment/backend/internal/persistence"
	"github.com/ruckus/MusicEnreachment/backend/internal/publication"
)

// TestMeasurePublicationPreparation is an opt-in, offline media-path experiment.
// It never starts the server, admits a publication or installs a candidate.
func TestMeasurePublicationPreparation(t *testing.T) {
	root, pinned := os.Getenv("MEASURE_MP3_ROOT"), os.Getenv("MEASURE_FFMPEG_DIR")
	if root == "" || pinned == "" {
		t.Skip("set MEASURE_MP3_ROOT and MEASURE_FFMPEG_DIR in the measurement container")
	}
	quota, err := os.ReadFile("/sys/fs/cgroup/cpu.max")
	if err != nil || strings.Join(strings.Fields(string(quota)), " ") != "600000 100000" {
		t.Fatalf("expected a six-CPU cgroup, got %q: %v", quota, err)
	}
	ffmpeg, ffprobe := filepath.Join(pinned, "ffmpeg"), filepath.Join(pinned, "ffprobe")
	inputs := measurementInputs(t, root, ffprobe)
	ctx := t.Context()
	scratch := t.TempDir()
	procs := 16
	_, oldLimit := tools.HeavySubprocessUsage()
	tools.SetHeavySubprocessLimit(procs)
	t.Cleanup(func() { tools.SetHeavySubprocessLimit(oldLimit) })
	commands, err := NewPublicationJobCommands(512<<10, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	validator := RealPublicationStageValidator{
		MetadataReader: metadata.Reader{}, Tools: measurementPinnedProbe(ffprobe),
		Probe: func(ctx context.Context, exe string, file sourcefs.RegularFile, container publication.AudioContainer) ([]byte, error) {
			demuxer, _ := publication.InputDemuxer(container)
			request, err := tools.BuildPublicationFileCommandRequest(exe, demuxer, nil)
			if err != nil {
				return nil, err
			}
			var output []byte
			err = file.Borrow(ctx, func(f *os.File) error {
				request.Input = f
				result, err := commands.RunFile(ctx, request)
				output = result.Output
				return err
			})
			return output, err
		},
	}
	prep := PublicationSimplePreparation{
		Commands: commands, FFmpegPath: ffmpeg, FFprobePath: ffprobe,
		Validator: validator, Metadata: metadata.Writer{}, MetadataReader: metadata.Reader{},
		PreparedLyrics: &persistence.PublicationPreparedLyrics{Source: "none"},
		CoverInput:     measurementCover(t), PrivateAudioInput: true, AudioCandidateLimit: publicationStagingAudioBytes,
	}
	// Execute one preparation to warm the metadata runtime and verify the fixture.
	if _, err := measurementWave(ctx, scratch, prep, inputs[:1], 1); err != nil {
		t.Fatal(err)
	}
	solo := inputs[len(inputs)/2]
	stage, err := os.MkdirTemp(scratch, "solo-")
	if err != nil {
		t.Fatal(err)
	}
	source, output := filepath.Join(stage, "input.mp3"), filepath.Join(stage, "candidate.m4a")
	if err := copyHeldPublicationSource(ctx, solo.frozen.Audio, source); err != nil {
		t.Fatal(err)
	}
	facts := solo.frozen.Audio.AudioFacts
	plan, err := publication.PlanAudioTransform(solo.frozen.Format, facts.AudioSourceFacts())
	if err != nil || plan.Action != publication.AudioCodecAAC {
		t.Fatalf("expected AAC encoding, got %+v: %v", plan, err)
	}
	argv, err := plan.FFmpegArgs(source, output, facts.StreamIndex, facts.Container)
	if err != nil {
		t.Fatal(err)
	}
	argv = append(argv[:len(argv)-1], "-fs", strconv.FormatInt(prep.AudioCandidateLimit, 10), output)
	for run := range 6 {
		cmd := exec.CommandContext(ctx, ffmpeg, argv...)
		start := time.Now()
		if log, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("solo encode: %v: %s", err, log)
		}
		elapsed := time.Since(start)
		probe, err := probeMeasurementInput(ctx, ffprobe, output, "mov")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkMeasurementDuration(probe.Duration, solo.duration); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(output); err != nil {
			t.Fatal(err)
		}
		if run != 0 { // warm-up
			t.Logf("solo %d wall=%.6f user=%.6f sys=%.6f", run, elapsed.Seconds(),
				cmd.ProcessState.UserTime().Seconds(), cmd.ProcessState.SystemTime().Seconds())
		}
	}
	t.Logf("solo source=%q bytes=%d duration=%.3f bitrate=%d", solo.frozen.Audio.RelativePath, solo.frozen.Audio.SizeBytes, solo.duration, plan.Bitrate)
	for block, order := range [][]int{{4, 8, 2, 7, 1, 6}, {1, 7, 6, 2, 8, 4}, {6, 2, 4, 1, 7, 8}} {
		rotated := append(slices.Clone(inputs[block*5:]), inputs[:block*5]...)
		for _, slots := range order {
			result, err := measurementWave(ctx, scratch, prep, rotated, slots)
			if err != nil {
				t.Fatalf("block %d slots %d: %v", block+1, slots, err)
			}
			record, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("wave block=%d slots=%d %s", block+1, slots, record)
		}
	}
}

type measurementPinnedProbe string

func (path measurementPinnedProbe) Executable(_ context.Context, _ []persistence.SourceAnalysisToolSelection, name string) (string, error) {
	if name != "ffprobe" {
		return "", fmt.Errorf("unexpected pinned tool: %s", name)
	}
	return string(path), nil
}

type measurementInput struct {
	frozen   persistence.PublicationInputs
	duration float64
}

type measurementStream struct {
	Index      int     `json:"index"`
	Codec      string  `json:"codec_name"`
	Type       string  `json:"codec_type"`
	Channels   int     `json:"channels"`
	SampleRate int     `json:"sample_rate,string"`
	Bitrate    *int    `json:"bit_rate,string"`
	Duration   float64 `json:"duration,string"`
}

func probeMeasurementInput(ctx context.Context, ffprobe, path, demuxer string) (measurementStream, error) {
	raw, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-f", demuxer, "-select_streams", "a",
		"-show_entries", "stream=index,codec_name,codec_type,channels,sample_rate,bit_rate,duration",
		"-of", "json", path).Output()
	if err != nil {
		return measurementStream{}, err
	}
	return measurementAudioStream(raw)
}

func measurementAudioStream(raw []byte) (measurementStream, error) {
	var probe struct {
		Streams []json.RawMessage
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return measurementStream{}, err
	}
	var audio []measurementStream
	for _, rawStream := range probe.Streams {
		var header struct {
			Type string `json:"codec_type"`
		}
		if err := json.Unmarshal(rawStream, &header); err != nil {
			return measurementStream{}, err
		}
		if header.Type != "audio" {
			continue
		}
		var stream measurementStream
		if err := json.Unmarshal(rawStream, &stream); err != nil {
			return measurementStream{}, err
		}
		audio = append(audio, stream)
	}
	if len(audio) != 1 || audio[0].Duration <= 0 {
		return measurementStream{}, fmt.Errorf("expected a single audio stream with positive duration")
	}
	return audio[0], nil
}

func checkMeasurementDuration(actual, source float64) error {
	// Account for MP3 duration estimation and AAC encoder padding.
	if math.Abs(actual-source) > 0.25 {
		return fmt.Errorf("candidate duration %.3fs differs from source %.3fs", actual, source)
	}
	return nil
}

func measurementInputs(t *testing.T, root, ffprobe string) []measurementInput {
	t.Helper()
	type source struct {
		name string
		info fs.FileInfo
	}
	var files []source
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".mp3") {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, source{name: filepath.ToSlash(name), info: info})
		return nil
	})
	const count = 16
	if err != nil || len(files) < count {
		t.Fatalf("need at least %d MP3s, got %d: %v", count, len(files), err)
	}
	slices.SortFunc(files, func(a, b source) int {
		switch {
		case a.info.Size() < b.info.Size():
			return -1
		case a.info.Size() > b.info.Size():
			return 1
		default:
			return strings.Compare(a.name, b.name)
		}
	})
	id := uuid.New()
	version := "measurement"
	selections := []persistence.SourceAnalysisToolSelection{
		{PackageKind: "ffmpeg", InstallationID: id, Executable: "ffmpeg", RelativePath: "ffmpeg", Version: version, VersionBanner: version},
		{PackageKind: "ffmpeg", InstallationID: id, Executable: "ffprobe", RelativePath: "ffprobe", Version: version, VersionBanner: version},
	}
	inputs := make([]measurementInput, 0, count)
	for i := range count {
		file := files[(2*i+1)*len(files)/(2*count)]
		stream, err := probeMeasurementInput(t.Context(), ffprobe, filepath.Join(root, file.name), "mp3")
		if err != nil || stream.Codec != "mp3" {
			t.Fatalf("probe MP3 %q: %+v, %v", file.name, stream, err)
		}
		lossless := false
		variantID := publicationFixtureDigest(t, filepath.Join(root, file.name))
		input := persistence.PublicationInputs{
			Version: persistence.PublicationInputsVersion, QualityPolicyVersion: publication.QualityPolicyVersion,
			IntentKind: "audio", Format: publication.AudioFormatM4A, InitialLyrics: &persistence.PublicationInitialLyricsInput{},
			DesiredTags: map[string][]string{"ARTIST": {"Measurement"}, "ALBUM": {"Measurement"}, "TITLE": {file.info.Name()}},
			Tools:       selections,
			Audio: &persistence.PublicationAudioInput{
				WorkID: id, RootID: id, LocationID: id, MediaVariantID: variantID, ProbeResultID: id,
				ConfiguredRootPath: root, InventoryRootPath: root, RelativePath: file.name,
				SizeBytes: file.info.Size(), MTime: sourceScanMtime(file.info.ModTime()).UTC(), AnalysisPolicyVersion: 1, FFProbeVersion: version,
				AudioFacts: persistence.PersistedAudioFacts{
					StreamIndex: stream.Index, Codec: stream.Codec, Channels: &stream.Channels,
					SampleRate: &stream.SampleRate, Bitrate: stream.Bitrate,
					Lossless: &lossless, Container: publication.AudioContainerMP3, SupportedSourceContainer: true,
				},
			},
		}
		t.Logf("input %d bytes=%d duration=%.3f path=%q", i, file.info.Size(), stream.Duration, file.name)
		inputs = append(inputs, measurementInput{frozen: input, duration: stream.Duration})
	}
	// Warm source pages for all variants; do not time the initial mount reads.
	for _, input := range inputs {
		if _, err := os.ReadFile(filepath.Join(root, input.frozen.Audio.RelativePath)); err != nil {
			t.Fatal(err)
		}
	}
	return inputs
}

func measurementCover(t *testing.T) *persistence.PublicationAttemptCoverInput {
	t.Helper()
	// A fixed ready PNG isolates embedding cost from native rendering/network.
	img := image.NewRGBA(image.Rect(0, 0, 1024, 1024))
	for y := range 1024 {
		for x := range 1024 {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * y), G: uint8((x ^ y) * 7), B: uint8(x + y*3), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(buf.Bytes())
	id := uuid.New()
	t.Logf("ready cover bytes=%d sha256=%x", buf.Len(), digest)
	return &persistence.PublicationAttemptCoverInput{
		State: "value", Mode: "automatic", Revision: 1, Generation: &id, OperationID: id, ReleaseID: id, SHA256: digest[:],
		Derivative: persistence.PublicationCoverDerivative{
			State: persistence.PublicationCoverDerivativeReady, Bytes: buf.Bytes(), Size: int64(buf.Len()), SHA256: digest[:],
		},
	}
}

type measurementResult struct {
	Wall        float64
	Preparation []float64
	CPU         map[string]int64
	StageBytes  int64
	Processes   int
}

func measurementWave(ctx context.Context, scratch string, prep PublicationSimplePreparation, inputs []measurementInput, slots int) (measurementResult, error) {
	dir, err := os.MkdirTemp(scratch, "wave-")
	if err != nil {
		return measurementResult{}, err
	}
	defer os.RemoveAll(dir)
	before, err := measurementCPU()
	if err != nil {
		return measurementResult{}, err
	}
	result := measurementResult{Preparation: make([]float64, len(inputs))}
	// Drain each private candidate after validation without reserving or
	// mutating a target path. The sampled peak is in-flight staging only.
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				var size int64
				_ = filepath.WalkDir(dir, func(_ string, ent fs.DirEntry, err error) error {
					if err == nil && ent.Type().IsRegular() {
						if info, err := ent.Info(); err == nil {
							size += info.Size()
						}
					}
					return nil // candidates may have just been removed
				})
				result.StageBytes = max(result.StageBytes, size)
				processes, _ := tools.HeavySubprocessUsage()
				result.Processes = max(result.Processes, processes)
			}
		}
	}()
	start := time.Now()
	var group sync.WaitGroup
	work := make(chan int)
	failed := make([]error, len(inputs))
	for range slots {
		group.Go(func() {
			for i := range work {
				begin := time.Now()
				failed[i] = measurementPrepareOne(ctx, dir, prep, inputs[i])
				result.Preparation[i] = time.Since(begin).Seconds()
			}
		})
	}
	for i := range inputs {
		work <- i
	}
	close(work)
	group.Wait()
	result.Wall = time.Since(start).Seconds()
	close(stop)
	<-sampled
	for i, err := range failed {
		if err != nil {
			return result, fmt.Errorf("%q: %w", inputs[i].frozen.Audio.RelativePath, err)
		}
	}
	result.CPU, err = measurementCPU()
	if err != nil {
		return result, err
	}
	for key, value := range before {
		result.CPU[key] -= value
	}
	return result, nil
}

func measurementPrepareOne(ctx context.Context, dir string, prep PublicationSimplePreparation, input measurementInput) error {
	stage, err := os.MkdirTemp(dir, "candidate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	source, output := filepath.Join(stage, "input.mp3"), filepath.Join(stage, "candidate.m4a")
	if err := copyHeldPublicationSource(ctx, input.frozen.Audio, source); err != nil {
		return err
	}
	validator := prep.Validator.(RealPublicationStageValidator)
	probe := validator.Probe
	validator.Probe = func(ctx context.Context, exe string, file sourcefs.RegularFile, container publication.AudioContainer) ([]byte, error) {
		raw, err := probe(ctx, exe, file, container)
		if err != nil {
			return nil, err
		}
		stream, err := measurementAudioStream(raw)
		if err != nil {
			return nil, err
		}
		return raw, checkMeasurementDuration(stream.Duration, input.duration)
	}
	prep.Validator = validator
	prepared, err := prep.Prepare(ctx, input.frozen, source, stage, output)
	if err != nil {
		return err
	}
	if prepared.CoverEmbedding == nil || prepared.CoverEmbedding.Outcome != "verified" {
		return fmt.Errorf("the ready PNG did not round-trip: %+v", prepared.CoverEmbedding)
	}
	file, err := os.Open(output)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func measurementCPU() (map[string]int64, error) {
	raw, err := os.ReadFile("/sys/fs/cgroup/cpu.stat")
	if err != nil {
		return nil, err
	}
	out := make(map[string]int64)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("unexpected cpu.stat line %q", line)
		}
		out[fields[0]], err = strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
