package tunnel

import (
	"os"
	"testing"

	"reagent/testutil/testlog"
)

func TestMain(m *testing.M) {
	testlog.Install()
	os.Exit(m.Run())
}
