package congestion

import (
	"fmt"
	"slices"

	"github.com/mengelbart/cca/registry"

	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlogwriter"
)

// Reno is the name of the default congestion controller.
const Reno = "reno"

// Names returns the names of all available congestion controllers.
func Names() []string {
	return append([]string{Reno}, registry.Names()...)
}

// IsReno reports whether name selects Reno.
func IsReno(name string) bool { return name == "" || name == Reno }

// ValidateName returns an error if name is not a known congestion controller.
// The empty name selects Reno.
func ValidateName(name string) error {
	if IsReno(name) || slices.Contains(registry.Names(), name) {
		return nil
	}
	return fmt.Errorf("unknown congestion controller: %q", name)
}

// QlogName returns the name logged in the qlog recovery_parameters_set event.
func QlogName(name string) string {
	if IsReno(name) {
		return "newreno"
	}
	return name
}

// New creates the congestion controller with the given name, falling back to Reno.
func New(name string, rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, qlogger qlogwriter.Recorder) SendAlgorithm {
	if !IsReno(name) {
		if s, ok := newCCASender(name, rttStats, initialMaxDatagramSize, qlogger); ok {
			return s
		}
	}
	return NewRenoSender(rttStats, initialMaxDatagramSize, qlogger)
}
