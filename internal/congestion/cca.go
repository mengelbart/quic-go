package congestion

import (
	"time"

	"github.com/mengelbart/cca"
	"github.com/mengelbart/cca/registry"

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

// newCCASender returns false if name is not registered in cca.
func newCCASender(
	name string,
	rttStats *utils.RTTStats,
	initialMaxDatagramSize protocol.ByteCount,
	qlogger qlogwriter.Recorder,
) (*ccaSender, bool) {
	cfg := cca.Config{RTT: rttStats, MaxDatagramSize: int(initialMaxDatagramSize)}
	if qlogger != nil {
		cfg.Tracer = qlogTracer{qlogger}
	}
	cc, ok := registry.New(name, cfg)
	if !ok {
		return nil, false
	}
	return &ccaSender{cc: cc}, true
}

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
	case cca.FieldsEvent:
		fields := e.Fields()
		ev := qlog.CongestionControllerEvent{EventName: e.Name(), Fields: make([]qlog.Field, len(fields))}
		for i, f := range fields {
			ev.Fields[i] = qlog.Field{Key: f.Key, Value: f.Value}
		}
		t.r.RecordEvent(ev)
	}
}
