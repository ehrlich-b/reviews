package sync

import (
	"os"
	"testing"
)

const testBridge = "mirror-bot"

// The tests' site: the mirror bot, the bridge app, and one Gitea user who is a GitHub login. No site has defaults in
// code.
func TestMain(m *testing.M) {
	SetBridge(testBridge)
	SetBridgeApp("acme-bridge")
	SetIdentity("", "giteauser=admin-login")
	os.Exit(m.Run())
}
