package persistence_test

import (
	"os"
	"testing"

	"github.com/ruckus/MusicEnreachment/backend/testsupport/testpostgres"
)

func TestMain(m *testing.M) {
	os.Exit(testpostgres.RunWithReuse(m))
}
