// Command limiterhelper is a fake managed tool used by the subprocess limiter
// test. It announces its identity and blocks until the test stops it.
package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	directory := os.Getenv("MELOTROVE_LIMITER_HELPER_DIR")
	if directory == "" {
		os.Exit(2)
	}
	identity := "job"
	for _, argument := range os.Args[1:] {
		switch {
		case argument == "-json":
			identity = "fpcalc"
		case argument == "-v":
			identity = "ffprobe"
		case strings.HasPrefix(argument, "--limiter-identity="):
			identity = strings.TrimPrefix(argument, "--limiter-identity=")
		}
	}
	if err := os.WriteFile(filepath.Join(directory, identity+".ready"), []byte("ready"), 0o600); err != nil {
		os.Exit(3)
	}
	time.Sleep(time.Minute)
}
