package tools

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestTechnicalFileArgumentsUseOnlyFDTransport(t *testing.T) {
	args := technicalFileArguments()
	joined := strings.Join(args, " ")
	for _, required := range []string{"-protocol_whitelist fd", "-show_format", "-show_streams", "-of json", "fd:"} {
		if !strings.Contains(joined, required) {
			t.Errorf("arguments %q missing %q", joined, required)
		}
	}
	if !strings.Contains(joined, "-fd "+fileTransportDescriptor()) {
		t.Errorf("arguments %q lack platform descriptor", joined)
	}
	for _, forbidden := range []string{"file:", "http", "concat", "pipe:"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("arguments contain forbidden %q: %q", forbidden, joined)
		}
	}
	if slices.Contains(args, "-show_entries") {
		t.Fatalf("technical request unexpectedly filters fields: %q", args)
	}
}

func TestBuildPublicationFileCommandRequestUsesClosedDemuxerAllowlist(t *testing.T) {
	input, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := input.Close(); err != nil {
			t.Errorf("close publication probe input: %v", err)
		}
	})

	for _, demuxer := range []string{"mp3", "flac", "wav", "ogg", "aac", "mov", "matroska"} {
		t.Run(demuxer, func(t *testing.T) {
			request, err := BuildPublicationFileCommandRequest("/managed/ffprobe", demuxer, input)
			if err != nil {
				t.Fatal(err)
			}
			if request.Input != input {
				t.Fatal("request did not retain borrowed input")
			}
			args := request.Args
			whitelist := slices.Index(args, "-protocol_whitelist")
			if whitelist < 0 || whitelist+1 >= len(args) || args[whitelist+1] != "fd" {
				t.Fatalf("protocol whitelist missing or broadened: %q", args)
			}
			fdInput := slices.Index(args, "fd:")
			format := slices.Index(args, "-f")
			if fdInput < 0 || format < 0 || format+1 >= fdInput || args[format+1] != demuxer {
				t.Fatalf("forced demuxer not applied before fd input: %q", args)
			}
			if demuxer == "mov" {
				for _, flag := range []string{"-enable_drefs", "-use_absolute_path"} {
					if slices.Index(args, flag) < 0 {
						t.Errorf("MOV arguments missing %s: %q", flag, args)
					}
				}
			}
			if demuxer == "aac" && slices.Contains(args, "-f") && args[slices.Index(args, "-f")+1] != "aac" {
				t.Fatalf("AAC output demuxer was unexpectedly selected: %q", args)
			}
		})
	}

	for _, demuxer := range []string{"", "aac_latm", "file", "http", "../../mov"} {
		if request, err := BuildPublicationFileCommandRequest("/managed/ffprobe", demuxer, input); err == nil || request.Executable != "" || request.Args != nil {
			t.Errorf("unsupported demuxer %q returned request %#v, error %v", demuxer, request, err)
		}
	}
}
