package collector

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
)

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
