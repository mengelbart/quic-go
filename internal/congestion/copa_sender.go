package congestion

import (
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
)

const (
	copaDelta             = 0.5
	copaInitialCwndPkts   = 5
	copaMinCwndPkts       = 2
	copaPacingFactor      = 2
	copaPacerBurstPackets = 2
	copaMinRTTWindow      = 10 * time.Second
	copaVelocityRTTs      = 3 // same direction for this many RTTs before the velocity doubles
	copaMaxVelocity       = 64
	copaLossBeta          = 0.85
)

const (
	qlogStateSlowStart qlog.CongestionState = "slow_start"
	qlogStateCopa      qlog.CongestionState = "default"
)

type copaDirection int8

const (
	copaNone copaDirection = iota
	copaUp
	copaDown
)

// windowedMin keeps the minimum of samples within a time window.
type windowedMin struct {
	samples []rttSample // increasing in time and rtt
}

func (w *windowedMin) Add(now monotime.Time, rtt time.Duration) {
	for len(w.samples) > 0 && w.samples[len(w.samples)-1].rtt >= rtt {
		w.samples = w.samples[:len(w.samples)-1]
	}
	w.samples = append(w.samples, rttSample{t: now, rtt: rtt})
}

// Get returns the minimum of the samples not older than window. The latest
// sample is always kept.
func (w *windowedMin) Get(now monotime.Time, window time.Duration) time.Duration {
	i := 0
	for i < len(w.samples)-1 && now.Sub(w.samples[i].t) > window {
		i++
	}
	if i > 0 {
		w.samples = append(w.samples[:0], w.samples[i:]...)
	}
	if len(w.samples) == 0 {
		return 0
	}
	return w.samples[0].rtt
}

// copaSender implements Copa's default mode (Arun and Balakrishnan, NSDI 2018):
// the window moves towards a target rate of 1/(delta * queueing delay).
type copaSender struct {
	rttStats        *utils.RTTStats
	pacer           *pacer
	maxDatagramSize protocol.ByteCount

	cwnd      protocol.ByteCount
	slowStart bool

	minRTT      windowedMin
	standingRTT windowedMin
	lastAckTime monotime.Time

	velocity     float64
	direction    copaDirection
	sameDirCount int
	cwndAtCheck  protocol.ByteCount
	lastCheck    monotime.Time

	largestSent           protocol.PacketNumber
	largestSentAtDecrease protocol.PacketNumber

	qlogger   qlogwriter.Recorder
	lastState qlog.CongestionState
}

var _ SendAlgorithm = &copaSender{}

// NewCopaSender makes a new Copa sender.
func NewCopaSender(rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, qlogger qlogwriter.Recorder) *copaSender {
	p := newPacer(initialMaxDatagramSize)
	p.maxBurstPackets = copaPacerBurstPackets
	c := &copaSender{
		rttStats:              rttStats,
		pacer:                 p,
		maxDatagramSize:       initialMaxDatagramSize,
		cwnd:                  copaInitialCwndPkts * initialMaxDatagramSize,
		slowStart:             true,
		velocity:              1,
		largestSent:           protocol.InvalidPacketNumber,
		largestSentAtDecrease: protocol.InvalidPacketNumber,
		qlogger:               qlogger,
	}
	c.maybeQlogState(qlogStateSlowStart, "")
	return c
}

// rttStanding returns the minimum RTT over the last half smoothed RTT.
func (c *copaSender) rttStanding() time.Duration {
	if c.lastAckTime.IsZero() {
		return c.rttStats.SmoothedRTT()
	}
	return c.standingRTT.Get(c.lastAckTime, c.rttStats.SmoothedRTT()/2)
}

func (c *copaSender) rttMin() time.Duration {
	if c.lastAckTime.IsZero() {
		return c.rttStats.MinRTT()
	}
	return c.minRTT.Get(c.lastAckTime, copaMinRTTWindow)
}

// rate returns cwnd / rttStanding.
func (c *copaSender) rate() bandwidth {
	rtt := c.rttStanding()
	if rtt == 0 {
		rtt = c.rttStats.SmoothedRTT()
	}
	if rtt == 0 {
		rtt = utils.DefaultInitialRTT
	}
	return bandwidthFromDelta(c.cwnd, rtt)
}

func (c *copaSender) pacerRate() bandwidth { return copaPacingFactor * c.rate() }

func (c *copaSender) TimeUntilSend() monotime.Time { return c.pacer.TimeUntilSend(c.pacerRate()) }

func (c *copaSender) HasPacingBudget(now monotime.Time) bool {
	return c.pacer.Budget(now, c.pacerRate()) >= c.maxDatagramSize
}

func (c *copaSender) OnPacketSent(sentTime monotime.Time, pn protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool) {
	c.pacer.SentPacket(sentTime, bytes, c.pacerRate())
	if isRetransmittable {
		c.largestSent = pn
	}
}

func (c *copaSender) CanSend(bytesInFlight protocol.ByteCount) bool { return bytesInFlight < c.cwnd }

func (c *copaSender) GetCongestionWindow() protocol.ByteCount { return c.cwnd }

func (c *copaSender) MaybeExitSlowStart() {}

func (c *copaSender) OnRTTSample(_, ackTime monotime.Time, rtt time.Duration) {
	c.lastAckTime = ackTime
	c.minRTT.Add(ackTime, rtt)
	c.standingRTT.Add(ackTime, rtt)
	c.maybeUpdateVelocity(ackTime)
}

// targetExceeded reports whether cwnd / rttStanding exceeds 1 / (delta * queueing delay).
func (c *copaSender) targetExceeded() bool {
	standing := c.rttStanding()
	dq := standing - c.rttMin()
	if dq <= 0 {
		return false
	}
	pkts := float64(c.cwnd) / float64(c.maxDatagramSize)
	return pkts*copaDelta*dq.Seconds() > standing.Seconds()
}

func (c *copaSender) OnPacketAcked(_ protocol.PacketNumber, ackedBytes, priorInFlight protocol.ByteCount) {
	if c.lastAckTime.IsZero() {
		return
	}
	exceeded := c.targetExceeded()
	// app-limited: don't grow the window beyond twice the bytes in flight
	cwndLimited := 2*priorInFlight >= c.cwnd
	if c.slowStart {
		if !exceeded {
			if cwndLimited {
				c.cwnd += ackedBytes
			}
			return
		}
		c.slowStart = false
		c.maybeQlogState(qlogStateCopa, "target_exceeded")
	}
	step := c.velocity * float64(ackedBytes) * float64(c.maxDatagramSize) / (copaDelta * float64(c.cwnd))
	if exceeded {
		c.cwnd = max(c.cwnd-protocol.ByteCount(step), copaMinCwndPkts*c.maxDatagramSize)
	} else if cwndLimited {
		c.cwnd += protocol.ByteCount(step)
	}
}

// maybeUpdateVelocity compares the window to the one an RTT ago: the velocity
// doubles once the window moved in the same direction for copaVelocityRTTs RTTs,
// and resets otherwise.
func (c *copaSender) maybeUpdateVelocity(now monotime.Time) {
	if c.lastCheck.IsZero() {
		c.lastCheck = now
		c.cwndAtCheck = c.cwnd
		return
	}
	if now.Sub(c.lastCheck) < c.rttStats.SmoothedRTT() {
		return
	}
	dir := copaNone
	switch {
	case c.cwnd > c.cwndAtCheck:
		dir = copaUp
	case c.cwnd < c.cwndAtCheck:
		dir = copaDown
	}
	if dir != copaNone && dir == c.direction {
		c.sameDirCount++
		if c.sameDirCount >= copaVelocityRTTs {
			c.velocity = min(2*c.velocity, copaMaxVelocity)
		}
	} else {
		c.sameDirCount = 0
		c.velocity = 1
	}
	c.direction = dir
	c.lastCheck = now
	c.cwndAtCheck = c.cwnd
	if c.qlogger != nil {
		c.qlogger.RecordEvent(qlog.CopaUpdated{
			RTTStanding: c.rttStanding(),
			RTTMin:      c.rttMin(),
			Velocity:    c.velocity,
			Direction:   c.direction.String(),
		})
	}
}

func (d copaDirection) String() string {
	switch d {
	case copaUp:
		return "up"
	case copaDown:
		return "down"
	}
	return "none"
}

// OnCongestionEvent reduces the window once per RTT of losses.
func (c *copaSender) OnCongestionEvent(pn protocol.PacketNumber) {
	if c.largestSentAtDecrease != protocol.InvalidPacketNumber && pn <= c.largestSentAtDecrease {
		return
	}
	c.largestSentAtDecrease = c.largestSent
	c.cwnd = max(protocol.ByteCount(copaLossBeta*float64(c.cwnd)), copaMinCwndPkts*c.maxDatagramSize)
	c.velocity = 1
	c.sameDirCount = 0
	if c.slowStart {
		c.slowStart = false
		c.maybeQlogState(qlogStateCopa, "loss")
	}
}

func (c *copaSender) OnECNCongestionEvent(pn protocol.PacketNumber) { c.OnCongestionEvent(pn) }

func (c *copaSender) OnSpuriousLoss(protocol.PacketNumber) {}

func (c *copaSender) SetMaxDatagramSize(s protocol.ByteCount) {
	c.maxDatagramSize = s
	c.cwnd = max(c.cwnd, copaMinCwndPkts*s)
	c.pacer.SetMaxDatagramSize(s)
}

// PacingRate returns cwnd / rttStanding, the rate Copa targets.
func (c *copaSender) PacingRate() uint64 { return uint64(c.rate() / bitsPerSecond) }

func (c *copaSender) maybeQlogState(s qlog.CongestionState, trigger string) {
	if c.qlogger == nil || s == c.lastState {
		return
	}
	c.qlogger.RecordEvent(qlog.CongestionStateUpdated{State: s, Trigger: trigger})
	c.lastState = s
}
