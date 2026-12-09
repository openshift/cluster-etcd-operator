package factory

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/component-base/metrics"
	"k8s.io/component-base/metrics/legacyregistry"
)

// adaptiveResyncJitterFactor is the relative jitter (up to +10%) applied to every
// scheduled resync delay so resyncs do not synchronize across controllers and operator
// processes (a thundering herd at the top of every interval).
const adaptiveResyncJitterFactor = 0.1

// adaptiveResyncConfig configures a self-tuning resync period for a controller.
//
// A periodic resync is a safety net: it exists to trigger sync() for changes the
// informers might have missed. While informer events are demonstrably being delivered,
// the safety net is not needed, so the interval backs off. As soon as informer activity
// is observed again, the interval tightens back to MinInterval.
type adaptiveResyncConfig struct {
	// minInterval is the resync interval used while the controller observes informer
	// activity, and the interval the ladder resets to on every informer event.
	minInterval time.Duration
	// maxInterval caps how far the resync interval grows while the controller is quiet.
	maxInterval time.Duration
}

func (c *adaptiveResyncConfig) nextInterval(current time.Duration) time.Duration {
	next := current * 2
	if next > c.maxInterval {
		next = c.maxInterval
	}
	return next
}

// newInformerEventSignal returns a buffered signal channel. The buffer of one together
// with the non-blocking send in notifyInformerEvent guarantees that notifying never
// blocks the informer event handler; a pending signal is enough to reset the backoff.
func newInformerEventSignal() chan struct{} {
	return make(chan struct{}, 1)
}

func notifyInformerEvent(signal chan struct{}) {
	select {
	case signal <- struct{}{}:
	default:
	}
}

// resyncIntervalMetric observes the current adaptive resync interval per controller so
// the self-tuning behavior is visible in operator metrics endpoints.
var resyncIntervalMetric = metrics.NewGaugeVec(
	&metrics.GaugeOpts{
		Subsystem:      "controller_factory",
		Name:           "adaptive_resync_interval_seconds",
		Help:           "Current resync interval of controllers with adaptive resync enabled: resets to the minimum on informer activity and grows up to the maximum while the controller is idle.",
		StabilityLevel: metrics.ALPHA,
	},
	[]string{"controller"},
)

func init() {
	legacyregistry.MustRegister(resyncIntervalMetric)
}

// runAdaptiveResync drives the periodic resync with a self-tuning interval. After every
// resync without observed informer activity the interval doubles (capped at
// maxInterval). Any informer activity resets the interval to minInterval and re-arms the
// timer from that moment: while events keep arriving, the timer keeps being pushed out,
// so in a healthy churning system the safety net contributes (almost) no extra syncs.
//
// The controller context passed to sync() in this case does not contain the object
// metadata or the object itself, exactly like a fixed resync.
func (c *baseController) runAdaptiveResync(ctx context.Context) {
	interval := c.adaptiveResync.minInterval
	resyncIntervalMetric.WithLabelValues(c.name).Set(interval.Seconds())

	timer := time.NewTimer(wait.Jitter(interval, adaptiveResyncJitterFactor))
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.informerEventSignal:
			// Informer activity was observed: tighten the safety net again and
			// re-arm the timer from now.
			interval = c.adaptiveResync.minInterval
			resyncIntervalMetric.WithLabelValues(c.name).Set(interval.Seconds())
			if !timer.Stop() {
				// drain the timer channel if it already fired
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait.Jitter(interval, adaptiveResyncJitterFactor))
		case <-timer.C:
			c.syncContext.Queue().Add(DefaultQueueKey)
			interval = c.adaptiveResync.nextInterval(interval)
			resyncIntervalMetric.WithLabelValues(c.name).Set(interval.Seconds())
			timer.Reset(wait.Jitter(interval, adaptiveResyncJitterFactor))
		}
	}
}
