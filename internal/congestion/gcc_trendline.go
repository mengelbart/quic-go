package congestion

import (
	"math"
	"time"

	"github.com/quic-go/quic-go/internal/monotime"
)

// Parameters follow libwebrtc's TrendlineEstimator and draft-ietf-rmcat-gcc-02.
const (
	gccBurstInterval          = 5 * time.Millisecond
	gccTrendlineWindow        = 20
	gccTrendlineSmoothing     = 0.9
	gccTrendlineThresholdGain = 4.0
	gccMaxDeltas              = 60
	gccOverusingTimeThreshold = 10 * time.Millisecond
	gccInitialThreshold       = 12.5 // ms
	gccMinThreshold           = 6.0  // ms
	gccMaxThreshold           = 600.0
	gccThresholdKUp           = 0.0087
	gccThresholdKDown         = 0.039
	gccMaxAdaptOffset         = 15.0 // ms
	gccMaxThresholdUpdateGap  = 100 * time.Millisecond
)

type bandwidthUsage uint8

const (
	usageNormal bandwidthUsage = iota
	usageUnderusing
	usageOverusing
)

func (u bandwidthUsage) String() string {
	switch u {
	case usageUnderusing:
		return "underusing"
	case usageOverusing:
		return "overusing"
	default:
		return "normal"
	}
}

type trendlinePoint struct {
	x, y float64 // arrival time (ms since first group), smoothed accumulated delay (ms)
}

// packetGroup aggregates RTT samples of packets sent within gccBurstInterval.
type packetGroup struct {
	firstSend monotime.Time
	lastSend  monotime.Time
	arrival   monotime.Time // estimated arrival of the last packet: lastSend + one-way-equivalent delay
	valid     bool
}

// trendlineEstimator estimates the delay gradient from sender-side RTT samples.
// A packet's "arrival" is approximated as its send time plus its RTT sample,
// so inter-group arrival deltas minus send deltas equal RTT differences.
type trendlineEstimator struct {
	current, prev packetGroup

	firstArrival   monotime.Time
	accumulated    float64
	smoothed       float64
	numDeltas      int
	points         []trendlinePoint
	prevTrend      float64
	threshold      float64
	lastThreshTime monotime.Time

	timeOverusing  time.Duration
	overuseCounter int
	usage          bandwidthUsage
	modifiedTrend  float64
}

func newTrendlineEstimator() *trendlineEstimator {
	return &trendlineEstimator{
		threshold:     gccInitialThreshold,
		timeOverusing: -1,
		points:        make([]trendlinePoint, 0, gccTrendlineWindow),
	}
}

// OnSample adds an RTT sample. It returns true when a group was completed and
// the detector state was updated.
func (t *trendlineEstimator) OnSample(sendTime, now monotime.Time, rtt time.Duration) bool {
	arrival := sendTime.Add(rtt)
	if !t.current.valid {
		t.current = packetGroup{firstSend: sendTime, lastSend: sendTime, arrival: arrival, valid: true}
		return false
	}
	if sendTime.Before(t.current.firstSend) {
		// reordered sample from an older group
		return false
	}
	if sendTime.Sub(t.current.firstSend) <= gccBurstInterval {
		if sendTime.After(t.current.lastSend) {
			t.current.lastSend = sendTime
		}
		if arrival.After(t.current.arrival) {
			t.current.arrival = arrival
		}
		return false
	}
	updated := false
	if t.prev.valid {
		sendDelta := t.current.lastSend.Sub(t.prev.lastSend)
		arrivalDelta := t.current.arrival.Sub(t.prev.arrival)
		t.update(arrivalDelta-sendDelta, sendDelta, t.current.arrival, now)
		updated = true
	}
	t.prev = t.current
	t.current = packetGroup{firstSend: sendTime, lastSend: sendTime, arrival: arrival, valid: true}
	return updated
}

func (t *trendlineEstimator) update(delayDelta, sendDelta time.Duration, arrival, now monotime.Time) {
	if t.firstArrival.IsZero() {
		t.firstArrival = arrival
	}
	if t.numDeltas < gccMaxDeltas {
		t.numDeltas++
	}
	t.accumulated += float64(delayDelta) / float64(time.Millisecond)
	t.smoothed = gccTrendlineSmoothing*t.smoothed + (1-gccTrendlineSmoothing)*t.accumulated
	if len(t.points) == gccTrendlineWindow {
		copy(t.points, t.points[1:])
		t.points = t.points[:gccTrendlineWindow-1]
	}
	t.points = append(t.points, trendlinePoint{
		x: float64(arrival.Sub(t.firstArrival)) / float64(time.Millisecond),
		y: t.smoothed,
	})
	trend := t.prevTrend
	if len(t.points) == gccTrendlineWindow {
		if slope, ok := linearFitSlope(t.points); ok {
			trend = slope
		}
	}
	t.detect(trend, sendDelta, now)
}

// detect runs the overuse detector. sendDelta is the send time between the last two groups.
func (t *trendlineEstimator) detect(trend float64, sendDelta time.Duration, now monotime.Time) {
	if t.numDeltas < 2 {
		t.usage = usageNormal
		return
	}
	modified := min(float64(t.numDeltas), gccMaxDeltas) * trend * gccTrendlineThresholdGain
	t.modifiedTrend = modified
	switch {
	case modified > t.threshold:
		if t.timeOverusing < 0 {
			// assume the overuse started halfway between the last two groups
			t.timeOverusing = sendDelta / 2
		} else {
			t.timeOverusing += sendDelta
		}
		t.overuseCounter++
		if t.timeOverusing > gccOverusingTimeThreshold && t.overuseCounter > 1 && trend >= t.prevTrend {
			t.timeOverusing = 0
			t.overuseCounter = 0
			t.usage = usageOverusing
		}
	case modified < -t.threshold:
		t.timeOverusing = -1
		t.overuseCounter = 0
		t.usage = usageUnderusing
	default:
		t.timeOverusing = -1
		t.overuseCounter = 0
		t.usage = usageNormal
	}
	t.prevTrend = trend
	t.updateThreshold(modified, now)
}

func (t *trendlineEstimator) updateThreshold(modified float64, now monotime.Time) {
	if t.lastThreshTime.IsZero() {
		t.lastThreshTime = now
	}
	abs := math.Abs(modified)
	if abs > t.threshold+gccMaxAdaptOffset {
		// large spikes (e.g. route changes) shouldn't move the threshold
		t.lastThreshTime = now
		return
	}
	k := gccThresholdKUp
	if abs < t.threshold {
		k = gccThresholdKDown
	}
	dt := min(now.Sub(t.lastThreshTime), gccMaxThresholdUpdateGap)
	t.threshold += k * (abs - t.threshold) * float64(dt) / float64(time.Millisecond)
	t.threshold = min(max(t.threshold, gccMinThreshold), gccMaxThreshold)
	t.lastThreshTime = now
}

func (t *trendlineEstimator) Usage() bandwidthUsage { return t.usage }

func linearFitSlope(points []trendlinePoint) (float64, bool) {
	var sumX, sumY float64
	for _, p := range points {
		sumX += p.x
		sumY += p.y
	}
	n := float64(len(points))
	avgX, avgY := sumX/n, sumY/n
	var num, den float64
	for _, p := range points {
		dx := p.x - avgX
		num += dx * (p.y - avgY)
		den += dx * dx
	}
	if den == 0 {
		return 0, false
	}
	return num / den, true
}
