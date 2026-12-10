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
	Copa = "copa"
)

// ValidateName returns an error if name is not a known congestion controller.
// The empty name selects Reno.
func ValidateName(name string) error {
	switch name {
	case "", Reno, GCC, Copa:
		return nil
	}
	return fmt.Errorf("unknown congestion controller: %q", name)
}

// QlogName returns the name logged in the qlog recovery_parameters_set event.
func QlogName(name string) string {
	switch name {
	case GCC, Copa:
		return name
	}
	return "newreno"
}

// New creates the congestion controller with the given name, falling back to Reno.
func New(name string, rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, qlogger qlogwriter.Recorder) SendAlgorithm {
	switch name {
	case GCC:
		return newCCASender(newGCC, rttStats, initialMaxDatagramSize, qlogger)
	case Copa:
		return newCCASender(newCopa, rttStats, initialMaxDatagramSize, qlogger)
	}
	return NewRenoSender(rttStats, initialMaxDatagramSize, qlogger)
}
