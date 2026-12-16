package collector

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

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
	slot    chan struct{}
}

type idleDevice struct {
	gpu    discovery.GPU
	source Source
	last   map[idleSeries]prometheus.Metric
}

type idleSeries struct {
	desc   *prometheus.Desc
	labels string
}

func (d *idleDevice) remember(m prometheus.Metric) {
	var metric dto.Metric
	if m.Write(&metric) != nil {
		return
	}
	var labels []byte
	// The wrapped collectors reuse descriptors and emit sorted ConstMetric labels.
	for _, l := range metric.GetLabel() {
		labels = strconv.AppendQuote(labels, l.GetName())
		labels = strconv.AppendQuote(labels, l.GetValue())
	}
	d.last[idleSeries{m.Desc(), string(labels)}] = m
}

func NewIdleGate(gpus []discovery.GPU, newSource func([]discovery.GPU) Source) *IdleGate {
	g := &IdleGate{Source: newSource(gpus), slot: make(chan struct{}, 1)}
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
	select {
	case g.slot <- struct{}{}:
		defer func() { <-g.slot }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var errs []error
	emit := func(m prometheus.Metric) {
		select {
		case ch <- m:
		case <-ctx.Done():
		}
	}
	for i := range g.devices {
		if ctx.Err() != nil {
			break
		}
		device := &g.devices[i]
		if runtimeSuspended(device.gpu) {
			for _, m := range device.last {
				emit(m)
			}
			continue
		}
		if ctx.Err() != nil {
			break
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
			if err == nil {
				device.remember(m)
			}
			emit(m)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}
