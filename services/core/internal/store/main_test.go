package store

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	os.Exit(RunTestsWithTemplate(m))
}
