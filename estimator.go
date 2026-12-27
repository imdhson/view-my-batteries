package main

import (
	"math"
	"slices"
	"time"
)

const (
	// ccCvKneePct is the battery percentage where Li-ion charging transitions
	// from constant-current (CC) to constant-voltage (CV) tapering.
	ccCvKneePct = 80.0
	// ccCvTaperK controls the CV slowdown curve: m(L) = 1 + k * ((L-80)/20)^2.
	// With k = 3.0, the 80%->100% phase averages 2.0x slower per percent than CC
	// and reaches 4.0x at 100%, closely matching typical Li-ion USB-PD profiles.
	ccCvTaperK = 3.0

	// Heartbeat interval is 10s; a gap longer than 60s indicates sleep/suspend
	// or a dropped connection, so any level interval spanning it is excluded.
	estimatorGapThreshold     = 60 * time.Second
	estimatorSessionStaleGap  = 10 * time.Minute
	estimatorMaxSamples       = 24
	estimatorSampleMaxAge     = 2 * time.Hour
	estimatorMinKeptSamples   = 4
	estimatorHardSampleMaxAge = 12 * time.Hour

	estimatorChargeHalfLifeSec    = 8 * 60.0  // 8 minutes
	estimatorDischargeHalfLifeSec = 12 * 60.0 // 12 minutes

	// Minimum plausible normalized seconds per 1% (2s/% = 1800%/h) and maximum (24h/%).
	estimatorMinPaceSec = 2.0
	estimatorMaxPaceSec = 24 * 3600.0
	// Micro-burst merge window for OS fuel gauges emitting rapid back-to-back ticks.
	estimatorMergeBurstSec = 5.0
	// Maximum effective prior weight used by live lag correction so sustained
	// load drops or charge limits smoothly adapt without freezing on old history.
	estimatorMaxEffectiveWeight = 3.0
)

// BatteryEstimate holds server-computed estimation parameters synchronized to
// every viewer via SSE so all clients render identical live remaining time and
// 2-decimal-place interpolation.
type BatteryEstimate struct {
	Ready                 bool       `json:"ready"`
	Stage                 string     `json:"stage"` // "measuring", "ready", "full", "empty"
	Transitions           int        `json:"transitions"`
	Direction             int        `json:"direction"` // +1 charging, -1 discharging
	NetDrainWhileCharging bool       `json:"netDrainWhileCharging,omitempty"`
	BasePaceSec           float64    `json:"basePaceSec,omitempty"`
	LocalPaceSec          float64    `json:"localPaceSec,omitempty"`
	EffectiveWeight       float64    `json:"effectiveWeight,omitempty"`
	AnchorLevel           float64    `json:"anchorLevel"`
	AnchorTime            *time.Time `json:"anchorTime,omitempty"`
	HasAnchor             bool       `json:"hasAnchor"`
	SampleCount           int        `json:"sampleCount"`
	Confidence            string     `json:"confidence,omitempty"` // "low", "medium", "high"
	NativePrecision       bool       `json:"nativePrecision,omitempty"`
}

type rateSample struct {
	at       time.Time
	dt       float64 // elapsed seconds
	units    float64 // CC-CV normalized % units (charging) or raw % (discharging)
	rawDelta float64 // raw percentage delta
	pace     float64 // dt / units
}

type reverseCandidate struct {
	active   bool
	pct      float64
	at       time.Time
	tainted  bool
}

type batteryEstimator struct {
	initialized     bool
	charging        bool
	direction       int // +1 charging, -1 discharging
	lastLevelPct    float64
	lastSampleAt    time.Time
	nativePrecision bool

	hasAnchor       bool
	anchorPct       float64
	anchorTime      time.Time
	intervalTainted bool
	transitions     int

	pendingReverse reverseCandidate
	samples        []rateSample
}

// ccCvMultiplier returns the relative charging pace multiplier m(L) at percent L.
func ccCvMultiplier(pct float64) float64 {
	if pct <= ccCvKneePct {
		return 1.0
	}
	if pct > 100.0 {
		pct = 100.0
	}
	x := (pct - ccCvKneePct) / (100.0 - ccCvKneePct)
	return 1.0 + ccCvTaperK*x*x
}

// ccCvAntiderivative returns F(L) = integral_0^L m(x) dx.
func ccCvAntiderivative(pct float64) float64 {
	if pct <= 0 {
		return 0
	}
	if pct > 100 {
		pct = 100
	}
	if pct <= ccCvKneePct {
		return pct
	}
	d := pct - ccCvKneePct
	span := 100.0 - ccCvKneePct
	return pct + ccCvTaperK*(span/3.0)*math.Pow(d/span, 3)
}

// ccCvBucketUnits returns the exact CC-CV normalized units for the 1% charging
// bucket starting at integer level pct (i.e. [pct, min(pct+1, 100)]).
func ccCvBucketUnits(pct float64) float64 {
	if pct >= 100 {
		return ccCvMultiplier(100)
	}
	lo := math.Max(0, pct)
	hi := math.Min(100, lo+1.0)
	span := hi - lo
	if span <= 1e-6 {
		return ccCvMultiplier(lo)
	}
	return (ccCvAntiderivative(hi) - ccCvAntiderivative(lo)) / span
}

// normalizedUnits returns the CC-CV normalized percent units between two levels.
func normalizedUnits(fromPct, toPct float64, dir int) float64 {
	if dir > 0 {
		lo, hi := fromPct, toPct
		if hi < lo {
			lo, hi = hi, lo
		}
		return math.Max(0, ccCvAntiderivative(hi)-ccCvAntiderivative(lo))
	}
	return math.Abs(toPct - fromPct)
}

func (e *batteryEstimator) resetSession(levelPct float64, charging bool, now time.Time) {
	e.initialized = true
	e.charging = charging
	if charging {
		e.direction = 1
	} else {
		e.direction = -1
	}
	e.lastLevelPct = levelPct
	e.lastSampleAt = now
	e.hasAnchor = false
	e.anchorPct = levelPct
	e.anchorTime = now
	e.intervalTainted = false
	e.transitions = 0
	e.pendingReverse = reverseCandidate{}
	e.samples = nil
}

func (e *batteryEstimator) observe(level float64, charging bool, now time.Time) {
	rawPct := level * 100.0
	rounded := math.Round(rawPct)
	if math.Abs(rawPct-rounded) > 1e-4 {
		e.nativePrecision = true
	} else {
		rawPct = rounded
	}

	if !e.initialized {
		e.resetSession(rawPct, charging, now)
		return
	}

	// Switching power cable resets the active estimation session cleanly so
	// different chargers or loads never contaminate each other.
	if charging != e.charging {
		e.resetSession(rawPct, charging, now)
		return
	}

	gap := now.Sub(e.lastSampleAt)
	if gap < 0 {
		gap = 0
	}
	e.lastSampleAt = now

	// Long offline/sleep session resets stale history completely.
	if gap > estimatorSessionStaleGap {
		e.resetSession(rawPct, charging, now)
		return
	}

	// Shorter sleep/network gap (> 60s): mark current interval tainted so sleep
	// time doesn't corrupt the active rate.
	if gap > estimatorGapThreshold {
		e.intervalTainted = true
		e.pendingReverse = reverseCandidate{}
	}

	delta := rawPct - e.lastLevelPct
	if math.Abs(delta) < 1e-6 {
		return
	}

	// If the level changed across a long gap, we don't know when the boundary
	// actually occurred, so discard the spanning interval and clear the anchor.
	if gap > estimatorGapThreshold {
		e.lastLevelPct = rawPct
		e.hasAnchor = false
		e.anchorPct = rawPct
		e.anchorTime = now
		e.intervalTainted = false
		e.pendingReverse = reverseCandidate{}
		return
	}

	stepDir := 1
	if delta < 0 {
		stepDir = -1
	}

	if stepDir == e.direction {
		// Same direction as active trend.
		e.pendingReverse = reverseCandidate{}
		e.recordForwardStep(rawPct, now)
		return
	}

	// Opposite direction to active trend.
	if e.charging {
		// Plugged in: could be net drain on an underpowered charger (dir +1 -> -1)
		// or recovery back to net charging (dir -1 -> +1). Filter single 1% bounces,
		// but flip on 2 consecutive opposite ticks or a >= 2% jump.
		if math.Abs(delta) >= 2.0-1e-6 {
			// Large unambiguous reverse step: flip direction and set anchor here.
			e.direction = stepDir
			e.samples = nil
			e.lastLevelPct = rawPct
			e.hasAnchor = true
			e.anchorPct = rawPct
			e.anchorTime = now
			e.intervalTainted = false
			e.transitions = 1
			e.pendingReverse = reverseCandidate{}
			return
		}

		if e.pendingReverse.active {
			// Second consecutive reverse step: flip direction AND record the
			// clean interval between the 1st and 2nd reverse tick!
			firstPct := e.pendingReverse.pct
			firstAt := e.pendingReverse.at
			firstTainted := e.pendingReverse.tainted

			e.direction = stepDir
			e.samples = nil
			e.pendingReverse = reverseCandidate{}
			e.hasAnchor = true
			e.anchorPct = firstPct
			e.anchorTime = firstAt
			e.intervalTainted = firstTainted
			e.transitions = 1
			e.lastLevelPct = firstPct

			e.recordForwardStep(rawPct, now)
			return
		}

		// First reverse 1% tick: hold as candidate without corrupting active samples.
		e.pendingReverse = reverseCandidate{
			active:  true,
			pct:     rawPct,
			at:      now,
			tainted: e.intervalTainted,
		}
		e.lastLevelPct = rawPct
		e.intervalTainted = true
		return
	}

	// Unplugged (charging == false) and level increased: OS voltage recovery or
	// fuel-gauge recalibration noise. Ignore as a rate sample and taint the next
	// drop so re-dropping back to the prior level doesn't inflate drain speed.
	e.lastLevelPct = rawPct
	e.intervalTainted = true
	e.hasAnchor = false
	e.anchorPct = rawPct
	e.anchorTime = now
}

func (e *batteryEstimator) recordForwardStep(newPct float64, now time.Time) {
	if !e.hasAnchor {
		// First clean boundary crossing (t_1): establish anchor, skip truncated
		// initial interval (t_0 -> t_1).
		e.lastLevelPct = newPct
		e.hasAnchor = true
		e.anchorPct = newPct
		e.anchorTime = now
		e.intervalTainted = false
		if e.transitions < 1 {
			e.transitions = 1
		}
		return
	}

	if e.intervalTainted {
		// Spanning a gap or calibration bounce: re-anchor cleanly without
		// polluting sample history.
		e.lastLevelPct = newPct
		e.anchorPct = newPct
		e.anchorTime = now
		e.intervalTainted = false
		if e.transitions < 1 {
			e.transitions = 1
		}
		return
	}

	dt := now.Sub(e.anchorTime).Seconds()
	units := normalizedUnits(e.anchorPct, newPct, e.direction)
	rawDelta := math.Abs(newPct - e.anchorPct)

	if units <= 1e-6 || dt <= 0 {
		e.lastLevelPct = newPct
		return
	}

	// Handle rapid OS burst ticks (e.g. two ticks within 5s): merge into the
	// most recent sample if one exists so total dL/dt stays exact.
	if dt < estimatorMergeBurstSec && len(e.samples) > 0 {
		last := &e.samples[len(e.samples)-1]
		if now.Sub(last.at).Seconds() < 30 {
			mergedDT := last.dt + dt
			mergedUnits := last.units + units
			mergedPace := mergedDT / mergedUnits
			if mergedPace >= estimatorMinPaceSec && mergedPace <= estimatorMaxPaceSec {
				last.at = now
				last.dt = mergedDT
				last.units = mergedUnits
				last.rawDelta += rawDelta
				last.pace = mergedPace
			}
			e.lastLevelPct = newPct
			e.anchorPct = newPct
			e.anchorTime = now
			return
		}
	}

	pace := dt / units
	if pace < estimatorMinPaceSec || pace > estimatorMaxPaceSec {
		// Implausible OS glitch: advance anchor without recording a bogus rate.
		e.lastLevelPct = newPct
		e.anchorPct = newPct
		e.anchorTime = now
		return
	}

	e.samples = append(e.samples, rateSample{
		at:       now,
		dt:       dt,
		units:    units,
		rawDelta: rawDelta,
		pace:     pace,
	})
	e.pruneSamples(now)

	e.lastLevelPct = newPct
	e.anchorPct = newPct
	e.anchorTime = now
	e.transitions++
	if e.transitions < 2 {
		e.transitions = 2
	}
}

func (e *batteryEstimator) pruneSamples(now time.Time) {
	if len(e.samples) == 0 {
		return
	}
	// Always drop extremely old samples (> 12h).
	kept := e.samples[:0]
	for _, s := range e.samples {
		if now.Sub(s.at) <= estimatorHardSampleMaxAge {
			kept = append(kept, s)
		}
	}
	e.samples = kept

	// Drop samples older than 2h while keeping at least estimatorMinKeptSamples
	// for very slow-draining devices.
	for len(e.samples) > estimatorMinKeptSamples && now.Sub(e.samples[0].at) > estimatorSampleMaxAge {
		e.samples = e.samples[1:]
	}
	if len(e.samples) > estimatorMaxSamples {
		e.samples = e.samples[len(e.samples)-estimatorMaxSamples:]
	}
}

func weightedMedian(values, weights []float64) float64 {
	type pair struct {
		v float64
		w float64
	}
	pairs := make([]pair, len(values))
	totalW := 0.0
	for i := range values {
		pairs[i] = pair{v: values[i], w: weights[i]}
		totalW += weights[i]
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if a.v < b.v {
			return -1
		}
		if a.v > b.v {
			return 1
		}
		return 0
	})
	half := totalW / 2.0
	cum := 0.0
	for _, p := range pairs {
		cum += p.w
		if cum >= half {
			return p.v
		}
	}
	return pairs[len(pairs)-1].v
}

func (e *batteryEstimator) computeRate() (basePaceSec, effectiveWeight float64, confidence string, ok bool) {
	n := len(e.samples)
	if n == 0 {
		return 0, 0, "", false
	}

	if n == 1 {
		s := e.samples[0]
		return s.pace, math.Min(math.Max(s.units, 1.0), estimatorMaxEffectiveWeight), "low", true
	}

	// Adaptive half-life: base 8m (charge) / 12m (discharge), stretched for
	// ultra-slow intervals so slow-draining devices still average several ticks.
	dts := make([]float64, n)
	for i, s := range e.samples {
		dts[i] = s.dt
	}
	slices.Sort(dts)
	medianDT := dts[n/2]

	baseHalfLife := estimatorDischargeHalfLifeSec
	if e.direction > 0 {
		baseHalfLife = estimatorChargeHalfLifeSec
	}
	halfLife := math.Max(baseHalfLife, 2.5*medianDT)

	latestAt := e.samples[n-1].at
	timeWeights := make([]float64, n)
	paces := make([]float64, n)
	for i, s := range e.samples {
		ageSec := math.Max(0, latestAt.Sub(s.at).Seconds())
		timeWeights[i] = math.Pow(2.0, -ageSec/halfLife)
		paces[i] = s.pace
	}

	// Robust outlier damping against weighted median when n >= 3.
	// If the latest two samples consistently shifted in the same direction
	// relative to the median (real load/charger change), don't over-damp them.
	medPace := weightedMedian(paces, timeWeights)
	finalWeights := make([]float64, n)
	recentShift := false
	if n >= 3 {
		rLast := paces[n-1] / medPace
		rPrev := paces[n-2] / medPace
		if (rLast > 1.5 && rPrev > 1.5) || (rLast < 0.67 && rPrev < 0.67) {
			recentShift = true
		}
	}

	const logThreshold = 0.5877866649021191 // ln(1.8)
	sumDT := 0.0
	sumUnits := 0.0
	sumW := 0.0
	for i, s := range e.samples {
		damp := 1.0
		if n >= 3 && medPace > 0 {
			if !(recentShift && i >= n-2) {
				logDev := math.Abs(math.Log(s.pace / medPace))
				if logDev > logThreshold {
					damp = logThreshold / logDev
				}
			}
		}
		w := timeWeights[i] * damp
		finalWeights[i] = w
		sumDT += w * s.dt
		sumUnits += w * s.units
		sumW += w
	}

	if sumUnits <= 0 || sumDT <= 0 {
		return 0, 0, "", false
	}
	basePace := sumDT / sumUnits

	// Weighted coefficient of variation for confidence assessment.
	varSum := 0.0
	for i, s := range e.samples {
		diff := s.pace - basePace
		varSum += finalWeights[i] * diff * diff
	}
	cv := 0.0
	if sumW > 0 && basePace > 0 {
		cv = math.Sqrt(varSum/sumW) / basePace
	}

	conf := "low"
	switch {
	case n >= 3 && cv <= 0.30:
		conf = "high"
	case n >= 2 && cv <= 0.55:
		conf = "medium"
	default:
		conf = "low"
	}

	effW := math.Min(math.Max(sumUnits, 1.0), estimatorMaxEffectiveWeight)
	return basePace, effW, conf, true
}

func (e *batteryEstimator) snapshot() *BatteryEstimate {
	if !e.initialized {
		return nil
	}

	est := &BatteryEstimate{
		Transitions:           min(e.transitions, 2),
		Direction:             e.direction,
		NetDrainWhileCharging: e.charging && e.direction < 0,
		AnchorLevel:           e.anchorPct,
		HasAnchor:             e.hasAnchor,
		SampleCount:           len(e.samples),
		NativePrecision:       e.nativePrecision,
	}
	if e.hasAnchor {
		t := e.anchorTime
		est.AnchorTime = &t
	}

	// Exact terminal states: 100% while charging (full), 0% while discharging (empty).
	if e.charging && e.lastLevelPct >= 99.999 {
		est.Stage = "full"
		est.AnchorLevel = 100
		return est
	}
	if !e.charging && e.lastLevelPct <= 0.001 {
		est.Stage = "empty"
		est.AnchorLevel = 0
		return est
	}

	basePace, effW, conf, ok := e.computeRate()
	if !ok {
		est.Stage = "measuring"
		est.AnchorLevel = e.lastLevelPct
		return est
	}

	localMult := 1.0
	if e.direction > 0 {
		localMult = ccCvBucketUnits(math.Floor(e.lastLevelPct))
	}

	est.Ready = true
	est.Stage = "ready"
	est.Transitions = 2
	est.BasePaceSec = basePace
	est.LocalPaceSec = basePace * localMult
	est.EffectiveWeight = effW
	est.Confidence = conf
	if !e.hasAnchor {
		est.AnchorLevel = e.lastLevelPct
	}
	return est
}
