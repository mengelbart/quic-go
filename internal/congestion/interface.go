package congestion

import (
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// A SendAlgorithm performs congestion control
type SendAlgorithm interface {
	TimeUntilSend() monotime.Time
	HasPacingBudget(now monotime.Time) bool
	OnPacketSent(sentTime monotime.Time, packetNumber protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool)
	CanSend(bytesInFlight protocol.ByteCount) bool
	GetCongestionWindow() protocol.ByteCount
	MaybeExitSlowStart()
	OnPacketAcked(number protocol.PacketNumber, ackedBytes, priorInFlight protocol.ByteCount)
	OnCongestionEvent(number protocol.PacketNumber)
	// OnECNCongestionEvent is called when an ACK frame increases the CE count.
	OnECNCongestionEvent(largestAcked protocol.PacketNumber)
	OnSpuriousLoss(number protocol.PacketNumber)
	SetMaxDatagramSize(protocol.ByteCount)
	// OnRTTSample is called for every new RTT sample, with the sample's ack-delay-adjusted RTT.
	OnRTTSample(sendTime, ackTime monotime.Time, rtt time.Duration)
	// PacingRate returns the sending rate in bits per second, or 0 if unknown.
	PacingRate() uint64
}
