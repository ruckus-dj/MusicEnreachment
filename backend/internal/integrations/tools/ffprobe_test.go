package tools

import (
	"strings"
	"testing"
)

func TestNewFFProbeRejectsRelativePath(t *testing.T) {
	if _, err := NewFFProbe("ffprobe"); err == nil {
		t.Fatal("NewFFProbe accepted a relative path")
	}
}

func TestReadBoundedStopsAtLimit(t *testing.T) {
	exact := readBounded(strings.NewReader(strings.Repeat("x", 16)), 16)
	if exact.overflow || len(exact.data) != 16 {
		t.Fatalf("exact limit result = (%d bytes, overflow %t)", len(exact.data), exact.overflow)
	}
	over := readBounded(strings.NewReader(strings.Repeat("x", 17)), 16)
	if !over.overflow || len(over.data) != 16 {
		t.Fatalf("over limit result = (%d bytes, overflow %t)", len(over.data), over.overflow)
	}
}
