package stats

import (
	"os"
	"testing"
)

// The tests' one aliased person; TestCalibrationBaseline adds the site's own from LOGIN_ALIASES.
func TestMain(m *testing.M) {
	SetAliases("old-login=admin-login")
	SetAliases(os.Getenv("LOGIN_ALIASES"))
	os.Exit(m.Run())
}
