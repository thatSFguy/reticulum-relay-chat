package service

import (
	"os"
	"testing"

	"github.com/thatSFguy/reticulum-go/rns"
)

// testAnnounceStampValue is the SPEC §4.7 stamp value this package's
// announces are ground to, and the value they are checked against.
const testAnnounceStampValue = 6

// TestMain makes stamps cheap. Since reticulum-go's RNS 1.6.2 sync every
// announce carries a §4.7 destination stamp ground to 25 bits, which
// takes seconds of every CPU per destination, and New prepares two.
// Link requests are stamped at 12.5 bits by default (§6.1.1), which
// outruns the library's 15 s stamp timeout under -race.
func TestMain(m *testing.M) {
	rns.SetAnnounceStampDifficultyForTesting(testAnnounceStampValue, testAnnounceStampValue)
	rns.SetDefaultLinkCostForTesting(4)
	os.Exit(m.Run())
}
