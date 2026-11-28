package service

import (
	"os"
	"testing"

	"github.com/ITG-Labs/sylph/services/core/internal/store"
)

func TestMain(m *testing.M) {
	os.Exit(store.RunTestsWithTemplate(m))
}
