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
	gccRampSkipOnProbe                = 2 * time.Second
	gccBacklogTimeout                 = 100 * time.Millisecond
	gccBandApproach                   = 500 * time.Millisecond // time constant for refilling up to a known capacity
	gccBandProbe                      = 500 * time.Millisecond // probe for more capacity after this long near the estimate without congestion
	gccEmptyQueue                     = 10 * time.Millisecond  // network queue considered empty below this
	gccBacklogDrainFactor             = 0.95                   // of the capacity estimate
	gccRecentRTTWindow                = 100 * time.Millisecond
	gccMaxMultiplicativeInc           = 0.5                  // per second
	gccStandingQueueShare             = 0.5                  // of the capacity before a standing queue: floor for delay-based cuts
	gccFastProbeMargin                = 1.05                 // acked rate above the capacity before a probe that confirms more capacity
	gccFastProbeInc                   = 2.0                  // per second, once a probe confirmed more capacity
	gccForeignQueueMin                = time.Second          // standing queue duration before a refill to the capacity from before
	gccQueueDrainMin                  = 5 * time.Millisecond // queueing delay decrease per RTT that counts as draining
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
	// Capacity estimate (kbit/s) measured without a standing queue, -1 if unknown.
	refCapacity float64
	// Reference capacity at the start of the current standing queue, -1 outside one.
	queueRefCapacity float64
	queueFloorHit    bool          // the share floor limited a cut during the current standing queue
	queueSince       monotime.Time // start of the current standing queue
	// The queueing delay decreased over the last RTT, sampled once per RTT.
	queueDraining bool
	drainRefDelay time.Duration
	drainRefTime  monotime.Time
	// Capacity to refill to after a standing queue disappeared, -1 if none.
	recoverCapacity float64
	// Capacity estimate (kbit/s) before the current probe, -1 if not probing.
	probeBase float64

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
		refCapacity:           -1,
		queueRefCapacity:      -1,
		recoverCapacity:       -1,
		probeBase:             -1,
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
	standing := c.standingQueue()
	switch {
	case standing && c.queueRefCapacity < 0:
		c.queueRefCapacity = c.refCapacity
		if c.queueRefCapacity < 0 {
			c.queueRefCapacity = float64(acked) / 1000
		}
		c.queueFloorHit = false
		c.queueSince = now
	case !standing && c.queueRefCapacity >= 0:
		// A queue that persisted through the cuts was caused by other flows:
		// the capacity estimate is stale, refill to the capacity from before.
		if c.queueFloorHit && now.Sub(c.queueSince) >= gccForeignQueueMin && (c.capacityAvg < 0 || c.capacityAvg < gccBeta*c.queueRefCapacity) {
			c.recoverCapacity = c.queueRefCapacity
			c.probeBase = float64(acked) / 1000
			c.capacityAvg = -1
		}
		c.queueRefCapacity = -1
	}
	queueDelay, _ := c.queueDelay()
	if srtt := c.rttStats.SmoothedRTT(); c.drainRefTime.IsZero() || now.Sub(c.drainRefTime) >= srtt {
		c.queueDraining = !c.drainRefTime.IsZero() && queueDelay < c.drainRefDelay-gccQueueDrainMin
		c.drainRefDelay, c.drainRefTime = queueDelay, now
	}
	switch {
	case usage == usageOverusing:
		if canDecrease {
			c.state = rcDecrease
		}
	case standing:
		trigger = "standing_queue"
		if canDecrease && now.Sub(c.lastDecrease) >= c.rttStats.SmoothedRTT() {
			c.state = rcDecrease
		} else {
			c.state = rcHold
		}
	case usage == usageUnderusing && queueDelay >= gccEmptyQueue:
		// wait for the queue to drain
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
			c.probeBase = c.capacityAvg
			c.capacityAvg = -1
			// the link has more capacity than estimated: skip the ramp's slow start
			c.rampStart = now.Add(-gccRampSkipOnReset)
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
			if now.Sub(c.bandSince) > gccBandProbe && !c.standingQueue() {
				// no congestion near the estimate for a while: probe for more capacity
				c.probeBase = c.capacityAvg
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
			inc := c.multiplicativeIncrease(streak)
			if c.probeBase >= 0 && float64(acked)/1000 > gccFastProbeMargin*c.probeBase {
				// the link has clearly more capacity than before the probe
				inc = gccFastProbeInc
			}
			newRate := bandwidth(float64(c.delayRate) * math.Pow(1+inc, dt.Seconds()))
			if target := c.refillTarget(); target >= 0 {
				// refill quickly up to the known capacity
				bandLow := target * 1000 / scale
				approach := float64(c.delayRate) + (bandLow-float64(c.delayRate))*min(dt.Seconds()/gccBandApproach.Seconds(), 1)
				newRate = max(newRate, bandwidth(approach))
				if c.capacityAvg < 0 && float64(newRate) >= 0.95*bandLow {
					c.recoverCapacity = -1
				}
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
		c.recoverCapacity = -1
		oldAvg, oldVar := c.capacityAvg, c.capacityVar
		if acked > 0 {
			c.updateCapacity(float64(acked) / 1000)
		}
		newRate := bandwidth(gccBeta * float64(base))
		if c.capacityAvg >= 0 && trigger != "standing_queue" {
			// Don't cut below gccBeta * capacity: overuse while a queue drains would cascade otherwise.
			// The estimate itself resets when the capacity drops.
			newRate = max(newRate, bandwidth(gccBeta*c.capacityAvg*1000/c.sendScale(now)))
		}
		if standing && c.queueRefCapacity >= 0 && !c.queueDraining {
			// A queue that doesn't drain despite the cuts is caused by other flows: keep a share of the capacity.
			if floor := bandwidth(gccStandingQueueShare * c.queueRefCapacity * 1000 / c.sendScale(now)); newRate < floor {
				newRate = floor
				c.queueFloorHit = true
			}
		}
		if newRate < c.delayRate {
			c.delayRate = newRate
			c.bandSince = 0
			c.probeBase = -1
			if !standing && c.capacityAvg >= 0 {
				c.refCapacity = c.capacityAvg
			}
			c.onDecrease(now)
			c.maybeQlogState(qlogStateDecrease, trigger)
		} else {
			c.capacityAvg, c.capacityVar = oldAvg, oldVar
			c.maybeQlogState(qlogStateHold, trigger)
		}
	case rcHold:
		c.maybeQlogState(qlogStateHold, trigger)
	}
	c.delayRate = min(max(c.delayRate, gccMinRate), gccMaxRate)
}

// refillTarget returns the capacity (kbit/s) to refill to quickly, -1 if none.
func (c *gccSender) refillTarget() float64 {
	if c.capacityAvg >= 0 {
		return c.capacityAvg - 3*c.capacityStd()
	}
	if c.recoverCapacity >= 0 {
		return gccBeta * c.recoverCapacity
	}
	return -1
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
	if s == c.lastState {
		return
	}
	if c.qlogger != nil {
		c.qlogger.RecordEvent(qlog.CongestionStateUpdated{State: s, Trigger: trigger})
	}
	c.lastState = s
}
