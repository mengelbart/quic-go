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
	copaDrainInterval     = 3 * time.Second // competitive mode: initial interval between drain probes
	copaMaxDrainInterval  = 12 * time.Second
	copaMinProbeGap       = 1500 * time.Millisecond // between probes triggered by a high delivery rate
	copaAloneRate         = 0.8                     // of the capacity: delivery rate that triggers an early probe
	copaForeignQueue      = 3                       // a queue this many windows (plus copaEmptyPackets) large isn't ours
	copaForeignRTTs       = 1
	copaDeliveryAlpha     = 0.25
	copaCapacityWindow    = 5 * time.Second
	copaNoReentry         = 3 * time.Second // after leaving competitive mode, only a foreign queue re-enters it
	copaModeRTTs          = 5               // the queue nearly empties within this many RTTs in default mode
	copaMaxModeWindow     = time.Second
	copaEmptyPackets      = 4 // in default mode, a queue of this many packets counts as nearly empty
	copaRateAlpha         = 0.125
	copaProbeEmptyPackets = 2
	copaProbeDrain        = 0.8 // probe window relative to the window without a standing queue
	copaMaxInvDeltaSS     = 32  // 1/delta grows additively above this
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
// towards a target rate of 1/(delta * queueing delay), with the queueing delay
// estimated as RTTstanding - RTTmin. Competitive mode, where 1/delta follows AIMD,
// is entered when the queue doesn't nearly empty within copaModeRTTs RTTs, or when
// it is much larger than our window. Drain probes, which reduce the window for
// about an RTT, detect when the competitor left. PacingRate reports a rate slightly
// below cwnd/srtt, for applications that follow it.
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
	// Drain probe in competitive mode: the window is reduced for about an RTT.
	// Without a competitor, packets sent after the queueing delay at the probe start see an empty queue.
	probeStart, lastProbe monotime.Time
	probeInterval         time.Duration
	probeSavedCwnd        protocol.ByteCount
	probeStartStanding    time.Duration
	probeMinRTT           time.Duration // of packets sent during the probe

	ackedSinceCheck protocol.ByteCount
	deliveryRate    float64       // EWMA of the acked rate per RTT, bytes/s
	capacityMax     windowedMin   // max of deliveryRate in default mode, bytes/s as a Duration
	foreignCount    int           // consecutive RTTs with a queue larger than our window can explain
	exitTime        monotime.Time // when competitive mode was left last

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
		capacityMax:           windowedMin{max: true},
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

func (c *copaSender) OnRTTSample(sendTime, ackTime monotime.Time, rtt time.Duration) {
	c.lastAckTime = ackTime
	c.minRTT.Add(ackTime, rtt)
	c.standingRTT.Add(ackTime, rtt)
	c.recentMin.Add(ackTime, rtt)
	c.recentMax.Add(ackTime, rtt)
	if !c.probeStart.IsZero() {
		c.updateDrainProbe(sendTime, ackTime, rtt)
	}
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
	c.ackedSinceCheck += ackedBytes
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
	dt := now.Sub(c.lastCheck)
	c.lastCheck = now
	c.cwndAtCheck = c.cwnd
	c.updateMode(now, dt)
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
// nearly empty within the last copaModeRTTs RTTs, or when the queue is much larger
// than our window. In competitive mode, 1/delta doubles per RTT until the first
// loss, then grows additively and shrinks on loss. Drain probes check whether the
// competitor left.
func (c *copaSender) updateMode(now monotime.Time, dt time.Duration) {
	if dt > 0 {
		sample := float64(c.ackedSinceCheck) / dt.Seconds()
		c.ackedSinceCheck = 0
		if c.deliveryRate == 0 {
			c.deliveryRate = sample
		}
		c.deliveryRate += copaDeliveryAlpha * (sample - c.deliveryRate)
		if !c.competitive && !c.slowStart {
			c.capacityMax.Add(now, time.Duration(c.deliveryRate))
		}
	}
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
	if c.modeSince.IsZero() {
		c.modeSince = now
	}
	if c.slowStart || !c.probeStart.IsZero() {
		return
	}
	if !c.competitive {
		if c.foreignQueue() {
			c.foreignCount++
		} else {
			c.foreignCount = 0
		}
		if c.foreignCount >= copaForeignRTTs {
			c.enterCompetitiveMode(now, "foreign_queue")
			return
		}
	}
	window := min(copaModeRTTs*srtt, copaMaxModeWindow)
	if now.Sub(c.modeSince) < window {
		return
	}
	if c.competitive {
		lastProbe := c.modeSince
		if !c.lastProbe.IsZero() && c.lastProbe.After(lastProbe) {
			lastProbe = c.lastProbe
		}
		since := now.Sub(lastProbe)
		early := since >= max(copaMinProbeGap, c.probeInterval/2) && c.capacityEstimate() > 0 && c.deliveryRate >= copaAloneRate*c.capacityEstimate()
		if since >= c.probeInterval || early {
			c.startDrainProbe(now, early)
			return
		}
	}
	var floor time.Duration
	if !c.competitive {
		floor = time.Duration(copaEmptyPackets * float64(c.maxDatagramSize) / c.avgRate * float64(time.Second))
	}
	nearlyEmpty := c.nearlyEmpty(now, window, floor)
	switch {
	case !nearlyEmpty && !c.competitive && (c.exitTime.IsZero() || now.Sub(c.exitTime) >= copaNoReentry):
		c.enterCompetitiveMode(now, "queue_not_empty")
	case nearlyEmpty && c.competitive:
		c.enterDefaultMode(now, "queue_empty")
	}
}

// capacityEstimate returns the maximum delivery rate in default mode over the last
// copaCapacityWindow, in bytes/s, or 0 if unknown. It doesn't expire in competitive mode.
func (c *copaSender) capacityEstimate() float64 {
	if len(c.capacityMax.samples) == 0 {
		return 0
	}
	if c.competitive {
		return float64(c.capacityMax.samples[0].rtt)
	}
	return float64(c.capacityMax.Get(c.lastAckTime, copaCapacityWindow))
}

// foreignQueue reports whether the queue, estimated from the queueing delay and
// the capacity, is much larger than our window.
func (c *copaSender) foreignQueue() bool {
	if c.capacityEstimate() == 0 {
		return false
	}
	dq := c.rttStanding() - c.rttMin()
	queue := dq.Seconds() * c.capacityEstimate()
	return queue > float64(copaForeignQueue*c.cwnd+copaEmptyPackets*c.maxDatagramSize)
}

func (c *copaSender) enterCompetitiveMode(now monotime.Time, trigger string) {
	c.competitiveMinRTT = c.rttMin()
	c.competitive = true
	c.invDeltaSS = true
	// a fair share of the queue is half of it
	if capacity := c.capacityEstimate(); capacity > 0 {
		queuePkts := (c.rttStanding() - c.rttMin()).Seconds() * capacity / float64(c.maxDatagramSize)
		c.invDelta = min(max(queuePkts/2, copaDefaultInvDelta), copaMaxInvDeltaSS)
		// start at half of the path's BDP including the queue
		c.cwnd = max(c.cwnd, protocol.ByteCount(capacity*c.rttStanding().Seconds()/2))
	}
	c.modeSince = now
	c.probeInterval = copaDrainInterval
	c.foreignCount = 0
	c.maybeQlogState(qlogStateCompete, trigger)
}

func (c *copaSender) startDrainProbe(now monotime.Time, early bool) {
	c.probeStart = now
	c.probeSavedCwnd = c.cwnd
	c.probeStartStanding = c.rttStanding()
	c.probeMinRTT = 0
	// without a competitor, this window drains the queue
	drain := copaProbeDrain * c.rttMin().Seconds() / c.probeStartStanding.Seconds()
	c.cwnd = max(protocol.ByteCount(drain*float64(c.cwnd)), copaMinCwndPkts*c.maxDatagramSize)
	if early {
		c.maybeQlogState(qlogStateDrainProbe, "probe_start_delivery_rate")
	} else {
		c.maybeQlogState(qlogStateDrainProbe, "probe_start")
	}
}

// updateDrainProbe runs for every RTT sample during a drain probe. The first packet
// sent at least the probe start's queueing delay after the probe start decides:
// if the queue was nearly empty, the competitor left.
func (c *copaSender) updateDrainProbe(sendTime, now monotime.Time, rtt time.Duration) {
	if sendTime.Before(c.probeStart) {
		return
	}
	if c.probeMinRTT == 0 || rtt < c.probeMinRTT {
		c.probeMinRTT = rtt
	}
	minRTT := c.rttMin()
	dq := c.probeStartStanding - minRTT
	if sendTime.Sub(c.probeStart) < dq {
		return
	}
	rate := c.capacityEstimate()
	if rate == 0 {
		rate = c.avgRate
	}
	threshold := max(time.Duration(copaNearlyEmpty*float64(dq)), time.Duration(copaProbeEmptyPackets*float64(c.maxDatagramSize)/rate*float64(time.Second)))
	c.probeStart = 0
	c.lastProbe = now
	if c.probeMinRTT-minRTT <= threshold {
		c.enterDefaultMode(now, "drain_probe")
		// the probe window already has no standing queue
		c.cwnd = max(c.cwnd, protocol.ByteCount(rate*minRTT.Seconds()))
		return
	}
	c.cwnd = max(c.cwnd, c.probeSavedCwnd)
	c.probeInterval = min(2*c.probeInterval, copaMaxDrainInterval)
	c.maybeQlogState(qlogStateCompete, "probe_failed")
}

// enterDefaultMode resets delta and shrinks the window by the standing queue.
func (c *copaSender) enterDefaultMode(now monotime.Time, trigger string) {
	capacity := c.capacityEstimate()
	c.competitive = false
	c.invDelta = copaDefaultInvDelta
	c.modeSince = now
	c.foreignCount = 0
	c.exitTime = now
	if capacity > 0 {
		// keep the estimate from before competitive mode for another window
		c.capacityMax.Add(now, time.Duration(capacity))
	}
	if standing := c.rttStanding(); standing > 0 {
		cwnd := float64(c.cwnd) * c.rttMin().Seconds() / standing.Seconds()
		if capacity > 0 {
			// alone, the window doesn't need to exceed the current BDP
			cwnd = min(cwnd, capacity*standing.Seconds())
		}
		c.cwnd = max(protocol.ByteCount(cwnd), copaMinCwndPkts*c.maxDatagramSize)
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

// PacingRate returns copaAppRateFactor * cwnd / min(srtt, 2 * RTTstanding), the
// rate an application should send at.
func (c *copaSender) PacingRate() uint64 {
	rtt := c.rttStats.SmoothedRTT()
	if standing := c.rttStanding(); standing > 0 {
		rtt = min(rtt, 2*standing)
	}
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
