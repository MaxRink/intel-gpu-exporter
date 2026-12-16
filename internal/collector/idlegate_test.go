package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
)

type idleTestSource struct {
	update func(context.Context, chan<- prometheus.Metric) error
}

func (*idleTestSource) Name() string                   { return "test" }
func (*idleTestSource) Available([]discovery.GPU) bool { return true }
func (s *idleTestSource) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	return s.update(ctx, ch)
}

func TestIdleGateCanceledScrapesDoNotPoll(t *testing.T) {
	first := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		queuedCtx, cancelQueued := context.WithCancel(t.Context())
		release, entered := make(chan struct{}), make(chan string, 8)
		gate := NewIdleGate([]discovery.GPU{first}, func(devices []discovery.GPU) Source {
			return &idleTestSource{update: func(context.Context, chan<- prometheus.Metric) error {
				path := devices[0].DevicePath
				entered <- path
				if path == first.DevicePath {
					<-release
				}
				return nil
			}}
		})
		ch := make(chan prometheus.Metric)
		active, queued := make(chan error, 1), make(chan error, 1)
		go func() { active <- gate.Update(ctx, ch) }()
		if got := <-entered; got != first.DevicePath {
			t.Errorf("first collection polled %s", got)
		}
		cancelQueued()
		go func() { queued <- gate.Update(queuedCtx, ch) }()
		synctest.Wait()
		select {
		case err := <-queued:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("queued error = %v, want canceled", err)
			}
		default:
			t.Error("canceled scrape is still waiting for the active read")
		}
		cancel()
		close(release)
		if err := <-active; !errors.Is(err, context.Canceled) {
			t.Errorf("active error = %v, want canceled", err)
		}
		synctest.Wait()
		if len(entered) != 0 {
			t.Errorf("%d device polls took place after cancellation", len(entered))
		}
	})
}

func TestIdleGateStreamsBeforeStallAndReplaysSuspendedPeer(t *testing.T) {
	first := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	second := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		release, stalled := make(chan struct{}), make(chan struct{})
		defer close(release)
		defer cancel()
		desc := prometheus.NewDesc("intel_gpu_test_reads", "test", nil, nil)
		gate := NewIdleGate([]discovery.GPU{first, second}, func(gpus []discovery.GPU) Source {
			return &idleTestSource{update: func(pollCtx context.Context, ch chan<- prometheus.Metric) error {
				if gpus[0].DevicePath == second.DevicePath {
					ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 2)
				} else if pollCtx == ctx {
					ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, 1)
					close(stalled)
					<-release
				} else if pollCtx != t.Context() {
					t.Error("overlapping hardware poll")
				}
				return nil
			}}
		})
		initial := make(chan prometheus.Metric, 2)
		if err := gate.Update(t.Context(), initial); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, second.DevicePath, map[string]string{"power/runtime_status": "suspended\n"})
		partial := make(chan prometheus.Metric, 2)
		go func() { _ = gate.Update(ctx, partial) }()
		<-stalled
		synctest.Wait()
		if len(partial) != 2 {
			t.Errorf("scrape did not stream both metrics before the stall; got %d", len(partial))
		}
		cancel()
		next, done := make(chan prometheus.Metric, 2), make(chan error, 1)
		go func() { done <- gate.Update(context.WithoutCancel(t.Context()), next) }()
		synctest.Wait()
		select {
		case err := <-done:
			if err == nil || len(next) != 1 {
				t.Errorf("later scrape: err=%v, metrics=%d; want busy error and one cached metric", err, len(next))
			}
		default:
			t.Error("later scrape waited for a stalled GPU")
		}
	})
}

func TestIdleGateKeepsLastSuccessfulPCIeSeries(t *testing.T) {
	gpu := i915GPU(t, nil, map[string]string{
		"power/runtime_status": "active\n",
		"current_link_width":   "8\n",
		"max_link_width":       "16\n",
	})
	gate := NewIdleGate([]discovery.GPU{gpu}, func(devices []discovery.GPU) Source { return NewPCIe(devices) })
	const width = `intel_gpu_pcie_current_link_width{` + i915Labels + `} 8`
	const oldMax = `intel_gpu_pcie_max_link_width{` + i915Labels + `} 16`
	const newMax = `intel_gpu_pcie_max_link_width{` + i915Labels + `} 32`
	assertSamples(t, gate, []string{width, oldMax})
	if err := os.Remove(filepath.Join(gpu.DevicePath, "current_link_width")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, gpu.DevicePath, map[string]string{"max_link_width": "32\n"})
	assertSamples(t, gate, []string{newMax})
	writeFiles(t, gpu.DevicePath, map[string]string{"power/runtime_status": "suspended\n"})
	assertSamples(t, gate, []string{width, newMax})
}

type countingSource struct {
	calls int
	desc  *prometheus.Desc
}

type trackingSource struct {
	gpus  []discovery.GPU
	reads map[string]int
}

func (c *trackingSource) Name() string                   { return "tracking" }
func (c *trackingSource) Available([]discovery.GPU) bool { return true }
func (c *trackingSource) Update(_ context.Context, _ chan<- prometheus.Metric) error {
	for _, gpu := range c.gpus {
		c.reads[gpu.DevicePath]++
	}
	return nil
}

func (c *countingSource) Name() string                        { return "counting" }
func (c *countingSource) Available(gpus []discovery.GPU) bool { return true }
func (c *countingSource) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	c.calls++
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, float64(c.calls))
	return nil
}

func TestIdleGateReplaysWhileSuspended(t *testing.T) {
	g := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	src := &countingSource{desc: prometheus.NewDesc("intel_gpu_test_calls", "test", nil, nil)}
	gate := NewIdleGate([]discovery.GPU{g}, func([]discovery.GPU) Source { return src })
	assertSamples(t, gate, []string{`intel_gpu_test_calls 1`})
	if err := os.WriteFile(filepath.Join(g.DevicePath, "power", "runtime_status"), []byte("suspended\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertSamples(t, gate, []string{`intel_gpu_test_calls 1`})
	if src.calls != 1 {
		t.Fatalf("suspended GPU must not be read, calls = %d", src.calls)
	}
	if err := os.WriteFile(filepath.Join(g.DevicePath, "power", "runtime_status"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertSamples(t, gate, []string{`intel_gpu_test_calls 2`})
}

func TestIdleGateZerosActualFrequencyAndPowerWhileSuspended(t *testing.T) {
	gpu := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	frequency := prometheus.NewDesc("intel_gpu_i915_frequency_actual_mhz", "test", nil, nil)
	power := prometheus.NewDesc("intel_gpu_gputop_power_watts", "test", []string{"rail"}, nil)
	source := &idleTestSource{update: func(_ context.Context, ch chan<- prometheus.Metric) error {
		ch <- prometheus.MustNewConstMetric(frequency, prometheus.GaugeValue, 1200)
		ch <- prometheus.MustNewConstMetric(power, prometheus.GaugeValue, 4.5, "GPU")
		return nil
	}}
	gate := NewIdleGate([]discovery.GPU{gpu}, func([]discovery.GPU) Source { return source })

	assertSamples(t, gate, []string{
		`intel_gpu_i915_frequency_actual_mhz 1200`,
		`intel_gpu_gputop_power_watts{rail="GPU"} 4.5`,
	})
	writeFiles(t, gpu.DevicePath, map[string]string{"power/runtime_status": "suspended\n"})
	assertSamples(t, gate, []string{
		`intel_gpu_i915_frequency_actual_mhz 0`,
		`intel_gpu_gputop_power_watts{rail="GPU"} 0`,
	})
}

func TestIdleGateDoesNotReadInitiallySuspendedGPU(t *testing.T) {
	g := i915GPU(t, nil, map[string]string{"power/runtime_status": "suspended\n"})
	src := &countingSource{desc: prometheus.NewDesc("intel_gpu_test_calls", "test", nil, nil)}
	assertSamples(t, NewIdleGate([]discovery.GPU{g}, func([]discovery.GPU) Source { return src }), nil)
	if src.calls != 0 {
		t.Fatalf("suspended GPU must not be read, calls = %d", src.calls)
	}
}

func TestIdleGateDoesNotReadSuspendedGPUWithActivePeer(t *testing.T) {
	active := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	suspended := i915GPU(t, nil, map[string]string{"power/runtime_status": "suspended\n"})
	reads := make(map[string]int)
	gpus := []discovery.GPU{active, suspended}
	gate := NewIdleGate(gpus, func(devices []discovery.GPU) Source {
		return &trackingSource{gpus: devices, reads: reads}
	})
	assertSamples(t, gate, nil)
	if reads[active.DevicePath] != 1 || reads[suspended.DevicePath] != 0 {
		t.Fatalf("active GPU reads = %d, suspended GPU reads = %d", reads[active.DevicePath], reads[suspended.DevicePath])
	}
	if err := os.WriteFile(filepath.Join(active.DevicePath, "power", "runtime_status"), []byte("suspended\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(suspended.DevicePath, "power", "runtime_status"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertSamples(t, gate, nil)
	if reads[active.DevicePath] != 1 || reads[suspended.DevicePath] != 1 {
		t.Fatalf("after switching, first GPU reads = %d, second GPU reads = %d", reads[active.DevicePath], reads[suspended.DevicePath])
	}
}

func TestIdleGateReplaysWhileSuspending(t *testing.T) {
	g := i915GPU(t, nil, map[string]string{"power/runtime_status": "active\n"})
	src := &countingSource{desc: prometheus.NewDesc("intel_gpu_test_calls", "test", nil, nil)}
	gate := NewIdleGate([]discovery.GPU{g}, func([]discovery.GPU) Source { return src })
	assertSamples(t, gate, []string{`intel_gpu_test_calls 1`})
	if err := os.WriteFile(filepath.Join(g.DevicePath, "power", "runtime_status"), []byte("suspending\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertSamples(t, gate, []string{`intel_gpu_test_calls 1`})
	if src.calls != 1 {
		t.Fatalf("suspending GPU must not be read, calls = %d", src.calls)
	}
	if err := os.WriteFile(filepath.Join(g.DevicePath, "power", "runtime_status"), []byte("active\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertSamples(t, gate, []string{`intel_gpu_test_calls 2`})
}

func TestIdleGateDoesNotReadInitiallySuspendingGPU(t *testing.T) {
	g := i915GPU(t, nil, map[string]string{"power/runtime_status": "suspending\n"})
	src := &countingSource{desc: prometheus.NewDesc("intel_gpu_test_calls", "test", nil, nil)}
	assertSamples(t, NewIdleGate([]discovery.GPU{g}, func([]discovery.GPU) Source { return src }), nil)
	if src.calls != 0 {
		t.Fatalf("suspending GPU must not be read, calls = %d", src.calls)
	}
}
