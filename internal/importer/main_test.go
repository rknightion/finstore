package importer_test

import (
	"testing"

	"github.com/rknightion/finstore/internal/testpg"
)

// The database tests share one PostgreSQL server, which testpg.Main stops.
func TestMain(m *testing.M) { testpg.Main(m) }
