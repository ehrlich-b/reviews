package server

import (
	"os"
	"testing"

	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

// The tests' mirror bot (GITEA_MIRROR_BOT). No site has defaults in code.
func TestMain(m *testing.M) {
	reviewsync.SetBridge("mirror-bot")
	os.Exit(m.Run())
}
