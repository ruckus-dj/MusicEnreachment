package testpostgres

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(RunWithReuse(m))
}
