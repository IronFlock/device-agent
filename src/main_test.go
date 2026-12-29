package main

import (
	"os"
	"reagent/testutil/testlog"
	"testing"
)

func TestMain(m *testing.M) {
	testlog.Install()
	os.Exit(m.Run())
}
