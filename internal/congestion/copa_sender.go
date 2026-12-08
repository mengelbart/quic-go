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
	copaDefaultInvDelta   = 2 // 1/delta in default mode
	copaInitialCwndPkts   = 5
	copaMinCwndPkts       = 2
	copaPacingFactor      = 2
	copaPacerBurstPackets = 2
	copaMinRTTWindow      = 10 * time.Second
	copaVelocityRTTs      = 3 // same direction for this many RTTs before the velocity doubles
	copaMaxVelocity       = 8
	copaLossBeta          = 0.85
	copaAppRateFactor     = 0.9
	copaDrainInterval     = 3 * time.Second // competitive mode: how often to check whether the queue drains without us
	copaModeRTTs          = 5               // the queue nearly empties within this many RTTs in default mode
	copaMaxModeWindow     = time.Second
	copaEmptyPackets      = 4 // in default mode, a queue of this many packets counts as nearly empty
	copaRateAlpha         = 0.125
	copaProbeEmptyPackets = 2
	copaProbeMinDrain     = 0.1
	copaProbeDrain        = 0.8 // probe window relative to the window without a standing queue
	copaMaxProbeRTTs      = 6
	copaMaxInvDeltaSS     = 24 // 1/delta grows additively above this
	copaInvDeltaBeta      = 0.7
	copaInvDeltaAI        = 2
	copaNearlyEmpty       = 0.1 // of the recent RTT range above the min RTT
)

const (
	qlogStateSlowStart qlog.CongestionState = "slow_start"
	qlogStateCopa      qlog.CongestionState = "default"
	qlogStateCompete   qlog.CongestionState = "competitive"
	// competitive mode with the window reduced to check whether the queue drains
	qlogStateDrainProbe qlog.CongestionState = "drain_probe"
)

type copaDirection int8

const (
	copaNone copaDirection = iota
	copaUp
	copaDown
)

// windowedMin keeps the minimum (or maximum) of samples within a time window.
type windowedMin struct {
	max     bool
	samples []rttSample // increasing in time, monotonic in rtt
}

func (w *windowedMin) Add(now monotime.Time, rtt time.Duration) {
	for len(w.samples) > 0 && (w.samples[len(w.samples)-1].rtt >= rtt) != w.max && w.samples[len(w.samples)-1].rtt != rtt {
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

// copaSender implements Copa (Arun and Balakrishnan, NSDI 2018): the window moves
// towards a target rate of 1/(delta * queueing delay). It switches to competitive
// mode, where 1/delta follows AIMD, when the queue doesn't nearly empty within
// copaModeRTTs RTTs.
type copaSender struct {
	rttStats        *utils.RTTStats
	pacer           *pacer
	maxDatagramSize protocol.ByteCount

	cwnd      protocol.ByteCount
	slowStart bool

	minRTT      windowedMin
	standingRTT windowedMin
	recentMin   windowedMin
	recentMax   windowedMin
	avgRate     float64 // EWMA of cwnd/srtt in bytes/s, updated once per RTT
	lastAckTime monotime.Time

	invDelta       float64
	competitive    bool
	modeSince      monotime.Time
	lossSinceCheck bool
	invDeltaSS     bool // 1/delta doubles per RTT until the first loss in competitive mode
	// min RTT when competitive mode was entered: the windowed min RTT would expire under a competitor's queue
	competitiveMinRTT time.Duration
	// drain probe in competitive mode: the window is reduced until the queue empties or stops shrinking
	probeStart, lastProbe monotime.Time
	probeSavedCwnd        protocol.ByteCount
	probeLastStanding     time.Duration
	probeStartStanding    time.Duration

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
		invDelta:              copaDefaultInvDelta,
		recentMax:             windowedMin{max: true},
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
	m := c.minRTT.Get(c.lastAckTime, copaMinRTTWindow)
	if c.competitive && c.competitiveMinRTT > 0 {
		m = min(m, c.competitiveMinRTT)
	}
	return m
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
	c.recentMin.Add(ackTime, rtt)
	c.recentMax.Add(ackTime, rtt)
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
	return pkts*dq.Seconds() > c.invDelta*standing.Seconds()
}

func (c *copaSender) OnPacketAcked(_ protocol.PacketNumber, ackedBytes, priorInFlight protocol.ByteCount) {
	if c.lastAckTime.IsZero() || !c.probeStart.IsZero() {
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
		c.exitSlowStart(c.lastAckTime)
		c.maybeQlogState(qlogStateCopa, "target_exceeded")
	}
	step := c.velocity * c.invDelta * float64(ackedBytes) * float64(c.maxDatagramSize) / float64(c.cwnd)
	if exceeded {
		c.cwnd = max(c.cwnd-protocol.ByteCount(step), copaMinCwndPkts*c.maxDatagramSize)
	} else if cwndLimited {
		c.cwnd += protocol.ByteCount(step)
	}
}

// exitSlowStart halves the window: the rate exceeded the target already an RTT ago.
func (c *copaSender) exitSlowStart(now monotime.Time) {
	c.slowStart = false
	c.cwnd = max(c.cwnd/2, copaMinCwndPkts*c.maxDatagramSize)
	c.modeSince = now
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
	c.updateMode(now)
	if c.qlogger != nil {
		c.qlogger.RecordEvent(qlog.CopaUpdated{
			RTTStanding: c.rttStanding(),
			RTTMin:      c.rttMin(),
			Velocity:    c.velocity,
			Direction:   c.direction.String(),
			InvDelta:    c.invDelta,
		})
	}
}

// updateMode runs once per RTT. Competitive mode is entered when the queue didn't
// nearly empty within the last copaModeRTTs RTTs, and left when it did. In
// competitive mode, 1/delta doubles per RTT until the first loss, then grows by 1
// per RTT and halves on loss.
func (c *copaSender) updateMode(now monotime.Time) {
	if c.competitive {
		switch {
		case c.lossSinceCheck:
			c.invDelta = max(c.invDelta*copaInvDeltaBeta, copaDefaultInvDelta)
			c.invDeltaSS = false
		case c.invDeltaSS && c.invDelta < copaMaxInvDeltaSS:
			c.invDelta = min(2*c.invDelta, copaMaxInvDeltaSS)
		default:
			c.invDelta += copaInvDeltaAI
		}
	}
	c.lossSinceCheck = false
	srtt := c.rttStats.SmoothedRTT()
	if srtt > 0 {
		r := float64(c.cwnd) / srtt.Seconds()
		if c.avgRate == 0 {
			c.avgRate = r
		}
		c.avgRate += copaRateAlpha * (r - c.avgRate)
	}
	window := min(copaModeRTTs*srtt, copaMaxModeWindow)
	if c.modeSince.IsZero() {
		c.modeSince = now
	}
	if !c.probeStart.IsZero() {
		c.updateDrainProbe(now, srtt)
		return
	}
	if c.slowStart || now.Sub(c.modeSince) < window {
		return
	}
	lastProbe := c.modeSince
	if !c.lastProbe.IsZero() && c.lastProbe.After(lastProbe) {
		lastProbe = c.lastProbe
	}
	if c.competitive && now.Sub(lastProbe) >= copaDrainInterval {
		c.probeStart = now
		c.probeSavedCwnd = c.cwnd
		c.probeLastStanding = c.rttStanding()
		c.probeStartStanding = c.probeLastStanding
		// without a competitor, this window drains the queue
		drain := copaProbeDrain * c.rttMin().Seconds() / c.probeLastStanding.Seconds()
		c.cwnd = max(protocol.ByteCount(drain*float64(c.cwnd)), copaMinCwndPkts*c.maxDatagramSize)
		c.maybeQlogState(qlogStateDrainProbe, "probe_start")
		return
	}
	var floor time.Duration
	if !c.competitive {
		floor = time.Duration(copaEmptyPackets * float64(c.maxDatagramSize) / c.avgRate * float64(time.Second))
	}
	nearlyEmpty := c.nearlyEmpty(now, window, floor)
	switch {
	case !nearlyEmpty && !c.competitive:
		c.competitiveMinRTT = c.rttMin()
		c.competitive = true
		c.invDeltaSS = true
		c.modeSince = now
		c.maybeQlogState(qlogStateCompete, "queue_not_empty")
	case nearlyEmpty && c.competitive:
		c.enterDefaultMode(now, "queue_empty")
	}
}

// updateDrainProbe runs once per RTT during a drain probe. The probe ends in
// default mode once the queue nearly empties, and is aborted once the standing
// RTT falls by less than copaProbeMinDrain per RTT, or after copaMaxProbeRTTs.
func (c *copaSender) updateDrainProbe(now monotime.Time, srtt time.Duration) {
	age := now.Sub(c.probeStart)
	standing := c.rttStanding()
	floor := time.Duration(copaProbeEmptyPackets * float64(c.maxDatagramSize) / c.avgRate * float64(time.Second))
	if age >= srtt && c.nearlyEmpty(now, age, floor) {
		c.probeStart = 0
		c.lastProbe = now
		c.enterDefaultMode(now, "drain_probe")
		// the probe window already has no standing queue
		c.cwnd = max(c.cwnd, protocol.ByteCount(float64(c.probeSavedCwnd)*c.rttMin().Seconds()/c.probeStartStanding.Seconds()))
		return
	}
	notFalling := age >= 2*srtt && float64(standing) > (1-copaProbeMinDrain)*float64(c.probeLastStanding)
	if notFalling || age >= copaMaxProbeRTTs*srtt {
		c.probeStart = 0
		c.lastProbe = now
		c.cwnd = max(c.cwnd, c.probeSavedCwnd)
		if notFalling {
			c.maybeQlogState(qlogStateCompete, "probe_queue_not_falling")
		} else {
			c.maybeQlogState(qlogStateCompete, "probe_timeout")
		}
		return
	}
	c.probeLastStanding = standing
}

// enterDefaultMode resets delta and shrinks the window by the standing queue.
func (c *copaSender) enterDefaultMode(now monotime.Time, trigger string) {
	c.competitive = false
	c.invDelta = copaDefaultInvDelta
	c.modeSince = now
	if standing := c.rttStanding(); standing > 0 {
		c.cwnd = max(protocol.ByteCount(float64(c.cwnd)*c.rttMin().Seconds()/standing.Seconds()), copaMinCwndPkts*c.maxDatagramSize)
	}
	c.velocity = 1
	c.sameDirCount = 0
	c.maybeQlogState(qlogStateCopa, trigger)
}

// nearlyEmpty reports whether the minimum RTT within window was within
// copaNearlyEmpty of the RTT range of that window, or floor, above the min RTT.
func (c *copaSender) nearlyEmpty(now monotime.Time, window, floor time.Duration) bool {
	minRTT := c.rttMin()
	recentMin := c.recentMin.Get(now, window)
	recentMax := c.recentMax.Get(now, window)
	threshold := max(time.Duration(copaNearlyEmpty*float64(recentMax-minRTT)), floor)
	return recentMin-minRTT <= threshold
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

// OnCongestionEvent reduces the window once per window of losses. In competitive
// mode, 1/delta is reduced at the next per-RTT update.
func (c *copaSender) OnCongestionEvent(pn protocol.PacketNumber) {
	if c.largestSentAtDecrease != protocol.InvalidPacketNumber && pn <= c.largestSentAtDecrease {
		return
	}
	c.largestSentAtDecrease = c.largestSent
	c.lossSinceCheck = true
	beta := copaLossBeta
	if c.competitive {
		beta = copaInvDeltaBeta
	}
	c.cwnd = max(protocol.ByteCount(beta*float64(c.cwnd)), copaMinCwndPkts*c.maxDatagramSize)
	c.velocity = 1
	c.sameDirCount = 0
	if c.slowStart {
		c.exitSlowStart(c.lastAckTime)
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
func (c *copaSender) PacingRate() uint64 {
	rtt := c.rttStats.SmoothedRTT()
	if rtt == 0 {
		rtt = utils.DefaultInitialRTT
	}
	return uint64(copaAppRateFactor * float64(bandwidthFromDelta(c.cwnd, rtt)/bitsPerSecond))
}

func (c *copaSender) maybeQlogState(s qlog.CongestionState, trigger string) {
	if c.qlogger == nil || s == c.lastState {
		return
	}
	c.qlogger.RecordEvent(qlog.CongestionStateUpdated{State: s, Trigger: trigger})
	c.lastState = s
}
