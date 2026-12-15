package collector

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
	"github.com/xsaveopt/intel_gpu_exporter/internal/sysutil"
)

// runtimeSuspended reports whether the GPU's PCI device is runtime-suspended
// or actively suspending. Reading power/runtime_status never resumes the device.
func runtimeSuspended(g discovery.GPU) bool {
	s, err := sysutil.ReadString(filepath.Join(g.DevicePath, "power", "runtime_status"))
	return err == nil && (s == "suspended" || s == "suspending")
}

// IdleGate replays cached samples per runtime-suspended GPU.
type IdleGate struct {
	Source
	devices []idleDevice
	mu      sync.Mutex
}

type idleDevice struct {
	gpu    discovery.GPU
	source Source
	last   []prometheus.Metric
}

func NewIdleGate(gpus []discovery.GPU, newSource func([]discovery.GPU) Source) *IdleGate {
	g := &IdleGate{Source: newSource(gpus)}
	for _, gpu := range gpus {
		deviceGPUs := []discovery.GPU{gpu}
		source := newSource(deviceGPUs)
		if source.Available(deviceGPUs) {
			g.devices = append(g.devices, idleDevice{gpu: gpu, source: source})
		}
	}
	return g
}

func (g *IdleGate) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	var errs []error
	for i := range g.devices {
		device := &g.devices[i]
		if runtimeSuspended(device.gpu) {
			for _, m := range device.last {
				ch <- m
			}
			continue
		}
		tmp := make(chan prometheus.Metric)
		done := make(chan []prometheus.Metric)
		go func() {
			var ms []prometheus.Metric
			for m := range tmp {
				ms = append(ms, m)
			}
			done <- ms
		}()
		err := device.source.Update(ctx, tmp)
		close(tmp)
		ms := <-done
		for _, m := range ms {
			ch <- m
		}
		if err == nil {
			device.last = ms
		} else {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
