package congestion

import (
	"fmt"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlogwriter"
)

// Names of the available congestion controllers.
const (
	Reno = "reno"
	GCC  = "gcc"
)

// ValidateName returns an error if name is not a known congestion controller.
// The empty name selects Reno.
func ValidateName(name string) error {
	switch name {
	case "", Reno, GCC:
		return nil
	}
	return fmt.Errorf("unknown congestion controller: %q", name)
}

// QlogName returns the name logged in the qlog recovery_parameters_set event.
func QlogName(name string) string {
	if name == GCC {
		return "gcc"
	}
	return "newreno"
}

// New creates the congestion controller with the given name, falling back to Reno.
func New(name string, rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, qlogger qlogwriter.Recorder) SendAlgorithm {
	if name == GCC {
		return NewGCCSender(rttStats, initialMaxDatagramSize, qlogger)
	}
	return NewRenoSender(rttStats, initialMaxDatagramSize, qlogger)
}
