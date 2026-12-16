package collector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
	"github.com/xsaveopt/intel_gpu_exporter/internal/sysutil"
)

// runtimeSuspended reports whether the GPU's PCI device is runtime-suspended
// or actively suspending. Reading power/runtime_status never resumes the device.
func runtimeSuspended(g discovery.GPU) (bool, bool) {
	s, err := sysutil.ReadString(filepath.Join(g.DevicePath, "power", "runtime_status"))
	return err == nil && (s == "suspended" || s == "suspending"), err == nil
}

type IdleGate struct {
	Source
	devices []idleDevice
}

type idleDevice struct {
	gpu    discovery.GPU
	source Source
	poll   sync.Mutex
	cache  sync.Mutex
	last   map[idleSeries]prometheus.Metric
}

type idleSeries struct {
	desc   *prometheus.Desc
	labels string
}

type zeroMetric struct {
	prometheus.Metric
}

func (m zeroMetric) Write(out *dto.Metric) error {
	if err := m.Metric.Write(out); err != nil {
		return err
	}
	zero := 0.0
	out.Gauge.Value = &zero
	return nil
}

func zeroWhenSuspended(m prometheus.Metric) bool {
	name := m.Desc().String()
	return strings.Contains(name, "_frequency_actual_mhz") || strings.Contains(name, "_power_watts")
}

func (d *idleDevice) remember(m prometheus.Metric) {
	var metric dto.Metric
	if m.Write(&metric) != nil {
		return
	}
	var labels []byte
	for _, l := range metric.GetLabel() {
		labels = strconv.AppendQuote(labels, l.GetName())
		labels = strconv.AppendQuote(labels, l.GetValue())
	}
	d.last[idleSeries{m.Desc(), string(labels)}] = m
}

func NewIdleGate(gpus []discovery.GPU, newSource func([]discovery.GPU) Source) *IdleGate {
	g := &IdleGate{Source: newSource(gpus)}
	for _, gpu := range gpus {
		deviceGPUs := []discovery.GPU{gpu}
		source := newSource(deviceGPUs)
		if source.Available(deviceGPUs) {
			g.devices = append(g.devices, idleDevice{gpu: gpu, source: source, last: make(map[idleSeries]prometheus.Metric)})
		}
	}
	return g
}

func (g *IdleGate) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	var wg sync.WaitGroup
	errs := make([]error, len(g.devices))
	for i := range g.devices {
		wg.Go(func() { errs[i] = g.devices[i].update(ctx, ch) })
	}
	wg.Wait()
	return errors.Join(append(errs, ctx.Err())...)
}

func (d *idleDevice) update(ctx context.Context, ch chan<- prometheus.Metric) error {
	if ctx.Err() != nil {
		return nil
	}
	emit := func(m prometheus.Metric) {
		select {
		case ch <- m:
		case <-ctx.Done():
		}
	}
	replay := func(zero bool) {
		d.cache.Lock()
		last := maps.Clone(d.last)
		d.cache.Unlock()
		for _, m := range last {
			if zero && zeroWhenSuspended(m) {
				m = zeroMetric{m}
			}
			emit(m)
		}
	}
	if !d.poll.TryLock() {
		replay(false)
		return fmt.Errorf("%s: previous GPU poll still in progress", d.gpu.Card)
	}
	defer d.poll.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if suspended, _ := runtimeSuspended(d.gpu); suspended {
		replay(true)
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	tmp := make(chan prometheus.Metric)
	done := make(chan []prometheus.Metric)
	go func() {
		var ms []prometheus.Metric
		for m := range tmp {
			ms = append(ms, m)
			emit(m)
		}
		done <- ms
	}()
	err := d.source.Update(ctx, tmp)
	close(tmp)
	ms := <-done
	if err == nil && ctx.Err() == nil {
		d.cache.Lock()
		for _, m := range ms {
			d.remember(m)
		}
		d.cache.Unlock()
	}
	return err
}
