package common

import (
	"errors"
	"strings"
	"testing"

	"github.com/KeibiSoft/KeibiDrop/internal/testkit"
	"github.com/KeibiSoft/KeibiDrop/pkg/session"
)

// In local mode the expected fingerprint is the "TOFU" marker until the
// handshake. A connect without discovery names reaches the fingerprint
// tiebreak, which must refuse with ErrNoLocalTiebreak, not slice the marker.
func TestConnect_TOFUMarker_IsAnErrorNotAPanic(t *testing.T) {
	for _, own := range []string{
		strings.Repeat("2", 86), // sorts below "TOFU": the creator branch
		strings.Repeat("z", 86), // sorts above "TOFU": the joiner branch
	} {
		kd := &KeibiDrop{
			logger:  testkit.DiscardLogger(),
			session: &session.Session{OwnFingerprint: own, ExpectedPeerFingerprint: "TOFU"},
		}
		if err := kd.connect(originUser); !errors.Is(err, ErrNoLocalTiebreak) {
			t.Fatalf("own %.1s...: connect = %v, want ErrNoLocalTiebreak", own, err)
		}
	}
}
