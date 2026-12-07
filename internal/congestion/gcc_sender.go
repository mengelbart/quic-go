package congestion

import (
	"math"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
	"github.com/quic-go/quic-go/internal/utils"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
)

const (
	gccInitialRate          bandwidth = 1_000_000 * bitsPerSecond
	gccMinRate              bandwidth = 50_000 * bitsPerSecond
	gccMaxRate              bandwidth = 1_000_000_000 * bitsPerSecond
	gccBeta                           = 0.85
	gccMultiplicativeInc              = 1.08 // per second
	gccMaxIncreaseFactor              = 1.5  // of the acked rate
	gccPacingFactor                   = 2.5
	gccAckedRateWindow                = 500 * time.Millisecond
	gccMinAckedRateSpan               = 150 * time.Millisecond
	gccCapacityAlpha                  = 0.05
	gccLossWindowPackets              = 20
	gccLossHigh                       = 0.10
	gccMinCwndPackets                 = 4
	gccCwndRTTs                       = 2
	gccPacerBurstPackets              = 2
	gccRateBucket                     = 40 * time.Millisecond // burst allowance above the target rate
	gccRateBucketFactor               = 1.15                  // bucket fill rate relative to the target
	gccStandingQueueMin               = 25 * time.Millisecond
	gccRampSkipOnReset                = 1500 * time.Millisecond
	gccRampSkipOnProbe                = time.Second
	gccBacklogTimeout                 = 100 * time.Millisecond
	gccBandApproach                   = 500 * time.Millisecond // time constant for refilling up to a known capacity
	gccBandProbe                      = time.Second            // probe for more capacity after this long near the estimate without congestion
	gccMaxBandProbe                   = 8 * time.Second
	gccEmptyQueue                     = 10 * time.Millisecond // network queue considered empty below this
	gccBacklogDrainFactor             = 0.95                  // of the capacity estimate
	gccRecentRTTWindow                = 100 * time.Millisecond
	gccMaxMultiplicativeInc           = 0.3 // per second
)

type rateControlState uint8

const (
	rcHold rateControlState = iota
	rcIncrease
	rcDecrease
)

const (
	qlogStateIncrease qlog.CongestionState = "increase"
	qlogStateHold     qlog.CongestionState = "hold"
	qlogStateDecrease qlog.CongestionState = "decrease"
)

type rttSample struct {
	t   monotime.Time
	rtt time.Duration
}

type bytesSample struct {
	t     monotime.Time
	bytes protocol.ByteCount
}

// rateWindow measures a byte rate over the last gccAckedRateWindow.
type rateWindow struct {
	samples []bytesSample
	total   protocol.ByteCount
}

func (w *rateWindow) Add(t monotime.Time, bytes protocol.ByteCount) {
	w.total += bytes
	if n := len(w.samples); n > 0 && w.samples[n-1].t == t {
		w.samples[n-1].bytes += bytes
		return
	}
	w.samples = append(w.samples, bytesSample{t: t, bytes: bytes})
}

func (w *rateWindow) Prune(now monotime.Time) {
	i := 0
	for i < len(w.samples) && now.Sub(w.samples[i].t) > gccAckedRateWindow {
		w.total -= w.samples[i].bytes
		i++
	}
	if i > 0 {
		w.samples = append(w.samples[:0], w.samples[i:]...)
	}
}

// Rate returns the rate over the window, or 0 if the window spans less than gccMinAckedRateSpan.
func (w *rateWindow) Rate(now monotime.Time) bandwidth {
	if len(w.samples) == 0 {
		return 0
	}
	span := now.Sub(w.samples[0].t)
	if span < gccMinAckedRateSpan {
		return 0
	}
	return bandwidthFromDelta(w.total, span)
}

// gccSender is a delay-based rate controller modeled after Google Congestion Control
// (draft-ietf-rmcat-gcc-02), driven by sender-side RTT samples instead of
// receiver feedback.
type gccSender struct {
	rttStats        *utils.RTTStats
	pacer           *pacer
	trendline       *trendlineEstimator
	maxDatagramSize protocol.ByteCount

	state          rateControlState
	delayRate      bandwidth
	lastUpdate     monotime.Time
	lastDecrease   monotime.Time
	lastSampleSend monotime.Time
	lastAckTime    monotime.Time
	acked          rateWindow
	bucketLimited  monotime.Time // last time the rate bucket blocked sending
	capacityAvg    float64       // kbit/s, -1 if unknown
	capacityVar    float64
	lossCount      int
	ackCount       int
	lossWindowEnd  monotime.Time

	// Token bucket filled at the target rate. It bounds the sustained send rate,
	// while the pacer at gccPacingFactor spreads short bursts.
	rateBudget     float64 // bytes, negative when in deficit
	rateBudgetTime monotime.Time

	recentRTTs []rttSample
	rampStart  monotime.Time // start of the multiplicative ramp: last decrease or capacity estimate reset
	bandSince  monotime.Time // when the rate entered the capacity band, zero if outside
	// Capacity estimate dropped for the current probe, negative if not probing.
	probeCapacity, probeCapacityVar float64
	probeInterval                   time.Duration

	largestSent protocol.PacketNumber
	// Losses of packets sent before the last decrease don't trigger another one.
	largestSentAtDecrease protocol.PacketNumber

	qlogger   qlogwriter.Recorder
	lastState qlog.CongestionState
}

var _ SendAlgorithm = &gccSender{}

// NewGCCSender makes a new delay-based GCC-style sender.
func NewGCCSender(rttStats *utils.RTTStats, initialMaxDatagramSize protocol.ByteCount, qlogger qlogwriter.Recorder) *gccSender {
	p := newPacer(initialMaxDatagramSize)
	p.maxBurstPackets = gccPacerBurstPackets
	c := &gccSender{
		rttStats:              rttStats,
		pacer:                 p,
		trendline:             newTrendlineEstimator(),
		maxDatagramSize:       initialMaxDatagramSize,
		state:                 rcIncrease,
		delayRate:             gccInitialRate,
		capacityAvg:           -1,
		probeCapacity:         -1,
		probeInterval:         gccBandProbe,
		largestSent:           protocol.InvalidPacketNumber,
		largestSentAtDecrease: protocol.InvalidPacketNumber,
		qlogger:               qlogger,
	}
	if qlogger != nil {
		c.lastState = qlogStateIncrease
		qlogger.RecordEvent(qlog.CongestionStateUpdated{State: qlogStateIncrease})
	}
	return c
}

func (c *gccSender) targetRate() bandwidth {
	return max(gccMinRate, c.delayRate)
}

func (c *gccSender) pacerRate() bandwidth {
	return bandwidth(float64(c.targetRate()) * gccPacingFactor)
}

func (c *gccSender) TimeUntilSend() monotime.Time {
	t := c.pacer.TimeUntilSend(c.pacerRate())
	if c.rateBudget < 0 && !c.rateBudgetTime.IsZero() {
		bytesPerSec := c.bucketFillRate()
		refill := c.rateBudgetTime.Add(time.Duration(-c.rateBudget/bytesPerSec*float64(time.Second)) + time.Microsecond)
		if t.IsZero() || refill.After(t) {
			t = refill
		}
	}
	return t
}

func (c *gccSender) HasPacingBudget(now monotime.Time) bool {
	c.refillRateBudget(now)
	if c.rateBudget < 0 {
		c.bucketLimited = now
		return false
	}
	return c.pacer.Budget(now, c.pacerRate()) >= c.maxDatagramSize
}

// bucketFillRate returns the bucket's fill rate in bytes per second.
// While the network queue is empty, a backlog may drain at up to
// gccBacklogDrainFactor times the capacity estimate.
func (c *gccSender) bucketFillRate() float64 {
	rate := float64(c.targetRate()/bytesPerSecond) * gccRateBucketFactor
	if c.capacityAvg >= 0 {
		if d, ok := c.queueDelay(); ok && d < gccEmptyQueue {
			rate = max(rate, gccBacklogDrainFactor*c.capacityAvg*1000/8)
		}
	}
	return rate
}

func (c *gccSender) rateBucketSize() float64 {
	return max(float64(c.targetRate()/bytesPerSecond)*gccRateBucket.Seconds(), float64(2*c.maxDatagramSize))
}

func (c *gccSender) refillRateBudget(now monotime.Time) {
	if c.rateBudgetTime.IsZero() {
		c.rateBudget = c.rateBucketSize()
		c.rateBudgetTime = now
		return
	}
	if dt := now.Sub(c.rateBudgetTime); dt > 0 {
		c.rateBudget = min(c.rateBudget+c.bucketFillRate()*dt.Seconds(), c.rateBucketSize())
		c.rateBudgetTime = now
	}
}

func (c *gccSender) OnPacketSent(sentTime monotime.Time, pn protocol.PacketNumber, bytes protocol.ByteCount, isRetransmittable bool) {
	c.refillRateBudget(sentTime)
	c.rateBudget -= float64(bytes)
	c.pacer.SentPacket(sentTime, bytes, c.pacerRate())
	if isRetransmittable {
		c.largestSent = pn
	}
}

func (c *gccSender) CanSend(bytesInFlight protocol.ByteCount) bool {
	return bytesInFlight < c.GetCongestionWindow()
}

// GetCongestionWindow bounds the bytes in flight to a few RTTs worth of the target rate.
func (c *gccSender) GetCongestionWindow() protocol.ByteCount {
	rtt := c.rttStats.SmoothedRTT()
	if rtt == 0 {
		return initialCongestionWindow * c.maxDatagramSize
	}
	bdp := protocol.ByteCount(uint64(c.targetRate()/bytesPerSecond) * uint64(rtt) / uint64(time.Second))
	return max(gccCwndRTTs*bdp, gccMinCwndPackets*c.maxDatagramSize)
}

func (c *gccSender) MaybeExitSlowStart() {}

func (c *gccSender) OnPacketAcked(_ protocol.PacketNumber, ackedBytes, _ protocol.ByteCount) {
	c.ackCount++
	if c.lastAckTime.IsZero() {
		return
	}
	c.acked.Add(c.lastAckTime, ackedBytes)
}

func (c *gccSender) OnRTTSample(sendTime, ackTime monotime.Time, rtt time.Duration) {
	c.lastAckTime = ackTime
	c.lastSampleSend = sendTime
	c.addRecentRTT(ackTime, rtt)
	c.acked.Prune(ackTime)
	c.maybeUpdateLossRate(ackTime)
	if c.trendline.OnSample(sendTime, ackTime, rtt) {
		c.updateDelayRate(ackTime)
		if c.qlogger != nil {
			c.qlogger.RecordEvent(qlog.GCCDelayDetectorUpdated{
				ModifiedTrend: c.trendline.modifiedTrend,
				Threshold:     c.trendline.threshold,
				Usage:         c.trendline.Usage().String(),
				CapacityKbps:  c.capacityAvg,
				CapacityStd:   c.capacityStdOrZero(),
			})
		}
	}
}

func (c *gccSender) addRecentRTT(now monotime.Time, rtt time.Duration) {
	i := 0
	for i < len(c.recentRTTs) && now.Sub(c.recentRTTs[i].t) > gccRecentRTTWindow {
		i++
	}
	if i > 0 {
		c.recentRTTs = append(c.recentRTTs[:0], c.recentRTTs[i:]...)
	}
	c.recentRTTs = append(c.recentRTTs, rttSample{t: now, rtt: rtt})
}

// standingQueue reports whether the minimum RTT of the last gccRecentRTTWindow
// exceeds the path's minimum RTT by more than max(gccStandingQueueMin, minRTT/2).
// The windowed minimum filters out ack delay jitter.
func (c *gccSender) standingQueue() bool {
	d, ok := c.queueDelay()
	return ok && d > max(gccStandingQueueMin, c.rttStats.MinRTT()/2)
}

// queueDelay estimates the network queueing delay as the minimum RTT of the last
// gccRecentRTTWindow minus the path's minimum RTT.
func (c *gccSender) queueDelay() (time.Duration, bool) {
	minRTT := c.rttStats.MinRTT()
	if minRTT == 0 || len(c.recentRTTs) == 0 {
		return 0, false
	}
	recent := c.recentRTTs[0].rtt
	for _, s := range c.recentRTTs[1:] {
		recent = min(recent, s.rtt)
	}
	return recent - minRTT, true
}

func (c *gccSender) updateDelayRate(now monotime.Time) {
	usage := c.trendline.Usage()
	acked := c.acked.Rate(now)
	trigger := usage.String()
	// Overuse seen by packets sent before the last decrease reflects the old rate.
	canDecrease := c.lastDecrease.IsZero() || c.lastSampleSend.After(c.lastDecrease)
	switch {
	case usage == usageOverusing:
		if canDecrease {
			c.state = rcDecrease
		}
	case c.standingQueue():
		trigger = "standing_queue"
		if canDecrease && now.Sub(c.lastDecrease) >= c.rttStats.SmoothedRTT() {
			c.state = rcDecrease
		} else {
			c.state = rcHold
		}
	case usage == usageUnderusing:
		c.state = rcHold
	default:
		if c.state == rcHold {
			c.state = rcIncrease
		}
	}

	dt := time.Duration(0)
	if !c.lastUpdate.IsZero() {
		dt = min(now.Sub(c.lastUpdate), time.Second)
	}
	c.lastUpdate = now

	switch c.state {
	case rcIncrease:
		// The capacity estimate is dropped once the acked rate clearly exceeds it.
		if c.capacityAvg >= 0 && acked > 0 && float64(acked)/1000 > c.capacityAvg+3*c.capacityStd() {
			c.capacityAvg = -1
			// the link has more capacity than estimated: skip the ramp's slow start
			c.rampStart = now.Add(-gccRampSkipOnReset)
		}
		if c.probeCapacity >= 0 && acked > 0 && float64(acked)/1000 > c.probeCapacity+3*c.probeCapacityStd() {
			// the probe found more capacity
			c.probeCapacity = -1
			c.probeInterval = gccBandProbe
		}
		var streak time.Duration
		if !c.rampStart.IsZero() {
			streak = now.Sub(c.rampStart)
		}
		scale := c.sendScale(now)
		inBand := c.capacityAvg >= 0 && float64(c.delayRate)*scale/1000 > c.capacityAvg-3*c.capacityStd()
		if inBand {
			if c.bandSince.IsZero() {
				c.bandSince = now
			}
			if now.Sub(c.bandSince) > c.probeInterval && !c.standingQueue() {
				// no congestion near the estimate for a while: probe for more capacity
				c.probeCapacity, c.probeCapacityVar = c.capacityAvg, c.capacityVar
				c.capacityAvg = -1
				c.rampStart = now.Add(-gccRampSkipOnProbe)
				c.bandSince = 0
				inBand = false
				streak = gccRampSkipOnProbe
			}
		} else {
			c.bandSince = 0
		}
		switch {
		case inBand:
			c.delayRate += c.additiveIncrease(dt)
		default:
			newRate := bandwidth(float64(c.delayRate) * math.Pow(1+c.multiplicativeIncrease(streak), dt.Seconds()))
			if c.capacityAvg >= 0 {
				// refill quickly up to the known capacity
				bandLow := (c.capacityAvg - 3*c.capacityStd()) * 1000 / scale
				approach := float64(c.delayRate) + (bandLow-float64(c.delayRate))*min(dt.Seconds()/gccBandApproach.Seconds(), 1)
				newRate = max(newRate, bandwidth(approach))
			}
			c.delayRate = newRate
		}
		if acked > 0 {
			c.delayRate = min(c.delayRate, bandwidth(gccMaxIncreaseFactor*float64(acked))+10_000*bitsPerSecond)
		}
		c.maybeQlogState(qlogStateIncrease, trigger)
	case rcDecrease:
		base := c.delayRate
		if acked > 0 {
			base = acked
			// Scale so that the send rate, not the target, ends up at gccBeta * acked.
			base = bandwidth(float64(acked) / c.sendScale(now))
		}
		c.state = rcHold
		oldAvg, oldVar := c.capacityAvg, c.capacityVar
		oldProbeCap, oldProbeInterval := c.probeCapacity, c.probeInterval
		failedProbe := false
		if c.probeCapacity >= 0 && acked > 0 {
			if float64(acked)/1000 >= c.probeCapacity-3*c.probeCapacityStd() {
				// the probe ended near the old estimate: restore it and probe less often
				c.capacityAvg, c.capacityVar = c.probeCapacity, c.probeCapacityVar
				c.probeInterval = min(2*c.probeInterval, gccMaxBandProbe)
				failedProbe = true
			}
			c.probeCapacity = -1
		}
		if acked > 0 {
			c.updateCapacity(float64(acked) / 1000)
		}
		newRate := bandwidth(gccBeta * float64(base))
		if c.capacityAvg >= 0 && (trigger != "standing_queue" || failedProbe) {
			// Don't cut below gccBeta * capacity: overuse while a queue drains would cascade otherwise.
			// The estimate itself resets when the capacity drops.
			newRate = max(newRate, bandwidth(gccBeta*c.capacityAvg*1000/c.sendScale(now)))
		}
		if newRate < c.delayRate {
			c.delayRate = newRate
			c.bandSince = 0
			c.onDecrease(now)
			c.maybeQlogState(qlogStateDecrease, trigger)
		} else {
			c.capacityAvg, c.capacityVar = oldAvg, oldVar
			c.probeCapacity, c.probeInterval = oldProbeCap, oldProbeInterval
			c.maybeQlogState(qlogStateHold, trigger)
		}
	case rcHold:
		c.maybeQlogState(qlogStateHold, trigger)
	}
	c.delayRate = min(max(c.delayRate, gccMinRate), gccMaxRate)
}

// sendScale returns the ratio of the send rate to the target: gccRateBucketFactor
// while a backlog drains through the rate bucket, 1 otherwise.
func (c *gccSender) sendScale(now monotime.Time) float64 {
	if !c.bucketLimited.IsZero() && now.Sub(c.bucketLimited) < gccBacklogTimeout {
		return gccRateBucketFactor
	}
	return 1
}

// multiplicativeIncrease returns the relative increase per second: 8%, doubling
// every second without overuse, up to gccMaxMultiplicativeInc.
func (c *gccSender) multiplicativeIncrease(streak time.Duration) float64 {
	return min((gccMultiplicativeInc-1)*math.Pow(2, streak.Seconds()), gccMaxMultiplicativeInc)
}

// additiveIncrease adds about one packet per response time (RTT + 100ms).
func (c *gccSender) additiveIncrease(dt time.Duration) bandwidth {
	responseTime := c.rttStats.SmoothedRTT() + 100*time.Millisecond
	perSecond := float64(c.maxDatagramSize*8) / responseTime.Seconds()
	return bandwidth(max(perSecond, 4000) * dt.Seconds())
}

func (c *gccSender) updateCapacity(kbps float64) {
	// a sample far below the estimate means the capacity dropped
	if c.capacityAvg < 0 || kbps < c.capacityAvg-3*c.capacityStd() {
		c.capacityAvg = kbps
		c.capacityVar = 0.4
		return
	}
	c.capacityAvg = (1-gccCapacityAlpha)*c.capacityAvg + gccCapacityAlpha*kbps
	norm := max(c.capacityAvg, 1)
	c.capacityVar = (1-gccCapacityAlpha)*c.capacityVar + gccCapacityAlpha*(c.capacityAvg-kbps)*(c.capacityAvg-kbps)/norm
	c.capacityVar = min(max(c.capacityVar, 0.4), 2.5)
}

func (c *gccSender) probeCapacityStd() float64 {
	return math.Sqrt(c.probeCapacityVar * c.probeCapacity)
}

func (c *gccSender) capacityStdOrZero() float64 {
	if c.capacityAvg < 0 {
		return 0
	}
	return c.capacityStd()
}

func (c *gccSender) capacityStd() float64 {
	return math.Sqrt(c.capacityVar * c.capacityAvg)
}

func (c *gccSender) maybeUpdateLossRate(now monotime.Time) {
	if c.lossWindowEnd.IsZero() {
		c.lossWindowEnd = now.Add(max(c.rttStats.SmoothedRTT(), 100*time.Millisecond))
		return
	}
	if now.Before(c.lossWindowEnd) || c.lossCount+c.ackCount < gccLossWindowPackets {
		return
	}
	if loss := float64(c.lossCount) / float64(c.lossCount+c.ackCount); loss > gccLossHigh {
		c.delayRate = max(gccMinRate, bandwidth(float64(c.targetRate())*(1-0.5*loss)))
		c.onDecrease(now)
		c.state = rcHold
		c.maybeQlogState(qlogStateDecrease, "loss")
	}
	c.lossCount, c.ackCount = 0, 0
	c.lossWindowEnd = now.Add(max(c.rttStats.SmoothedRTT(), 100*time.Millisecond))
}

func (c *gccSender) onDecrease(now monotime.Time) {
	c.lastDecrease = now
	c.rampStart = now
	c.largestSentAtDecrease = c.largestSent
	c.lossCount, c.ackCount = 0, 0
	c.lossWindowEnd = now.Add(max(c.rttStats.SmoothedRTT(), 100*time.Millisecond))
}

func (c *gccSender) OnCongestionEvent(pn protocol.PacketNumber) {
	if c.largestSentAtDecrease == protocol.InvalidPacketNumber || pn > c.largestSentAtDecrease {
		c.lossCount++
	}
}

func (c *gccSender) OnECNCongestionEvent(pn protocol.PacketNumber) { c.OnCongestionEvent(pn) }

func (c *gccSender) OnSpuriousLoss(protocol.PacketNumber) {
	if c.lossCount > 0 {
		c.lossCount--
	}
}

func (c *gccSender) SetMaxDatagramSize(s protocol.ByteCount) {
	c.maxDatagramSize = s
	c.pacer.SetMaxDatagramSize(s)
}

func (c *gccSender) PacingRate() uint64 { return uint64(c.targetRate() / bitsPerSecond) }

func (c *gccSender) maybeQlogState(s qlog.CongestionState, trigger string) {
	if c.qlogger == nil || s == c.lastState {
		return
	}
	c.qlogger.RecordEvent(qlog.CongestionStateUpdated{State: s, Trigger: trigger})
	c.lastState = s
}
