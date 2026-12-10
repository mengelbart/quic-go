package congestion

import (
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/copa"
	"github.com/mengelbart/cca/gcc"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
)

// ccaSender adapts a cca.Controller to SendAlgorithm.
type ccaSender struct {
	cc cca.Controller
}

var _ SendAlgorithm = &ccaSender{}

func newCCASender(
	newController func(cca.Config) cca.Controller,
	rttStats *utils.RTTStats,
	initialMaxDatagramSize protocol.ByteCount,
	qlogger qlogwriter.Recorder,
) *ccaSender {
	cfg := cca.Config{RTT: rttStats, MaxDatagramSize: int(initialMaxDatagramSize)}
	if qlogger != nil {
		cfg.Tracer = qlogTracer{qlogger}
	}
	return &ccaSender{cc: newController(cfg)}
}

func newCopa(cfg cca.Config) cca.Controller { return copa.New(cfg) }
func newGCC(cfg cca.Config) cca.Controller  { return gcc.New(cfg) }

func (s *ccaSender) TimeUntilSend() monotime.Time {
	t, ok := s.cc.TimeUntilSend()
	if !ok {
		return 0
	}
	return monotime.Time(t)
}

func (s *ccaSender) HasPacingBudget(now monotime.Time) bool {
	return s.cc.HasPacingBudget(cca.Time(now))
}

func (s *ccaSender) OnPacketSent(sentTime monotime.Time, pn protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool) {
	s.cc.OnPacketSent(cca.Time(sentTime), uint64(pn), int(bytes), isRetransmittable)
}

func (s *ccaSender) CanSend(bytesInFlight protocol.ByteCount) bool {
	return s.cc.CanSend(int(bytesInFlight))
}

func (s *ccaSender) GetCongestionWindow() protocol.ByteCount {
	return protocol.ByteCount(s.cc.CongestionWindow())
}

func (s *ccaSender) MaybeExitSlowStart() {}

// OnPacketAcked leaves SentAt and Arrival unset.
func (s *ccaSender) OnPacketAcked(pn protocol.PacketNumber, ackedBytes, priorInFlight protocol.ByteCount) {
	s.cc.OnPacketAcked(cca.AckedPacket{Seq: uint64(pn), Size: int(ackedBytes)}, int(priorInFlight))
}

func (s *ccaSender) OnCongestionEvent(pn protocol.PacketNumber) {
	s.cc.OnPacketLost(uint64(pn), 0)
}

func (s *ccaSender) OnECNCongestionEvent(largestAcked protocol.PacketNumber) {
	s.cc.OnECNCE(uint64(largestAcked))
}

func (s *ccaSender) OnSpuriousLoss(pn protocol.PacketNumber) {
	s.cc.OnSpuriousLoss(uint64(pn))
}

func (s *ccaSender) SetMaxDatagramSize(size protocol.ByteCount) {
	s.cc.SetMaxDatagramSize(int(size))
}

func (s *ccaSender) OnRTTSample(sendTime, ackTime monotime.Time, rtt time.Duration) {
	s.cc.OnRTTSample(cca.Time(sendTime), cca.Time(ackTime), rtt)
}

func (s *ccaSender) PacingRate() uint64 { return s.cc.PacingRate() }

// qlogTracer records cca events as qlog events.
type qlogTracer struct {
	r qlogwriter.Recorder
}

func (t qlogTracer) Event(e cca.Event) {
	switch e := e.(type) {
	case cca.StateUpdated:
		t.r.RecordEvent(qlog.CongestionStateUpdated{State: qlog.CongestionState(e.New), Trigger: e.Trigger})
	case cca.CopaUpdated:
		t.r.RecordEvent(qlog.CopaUpdated{
			RTTStanding: e.RTTStanding,
			RTTMin:      e.RTTMin,
			Velocity:    e.Velocity,
			Direction:   e.Direction,
			InvDelta:    e.InvDelta,
		})
	case cca.GCCDelayDetectorUpdated:
		t.r.RecordEvent(qlog.GCCDelayDetectorUpdated{
			ModifiedTrend: e.ModifiedTrend,
			Threshold:     e.Threshold,
			Usage:         e.Usage,
			CapacityKbps:  e.CapacityKbps,
			CapacityStd:   e.CapacityStd,
		})
	}
}
