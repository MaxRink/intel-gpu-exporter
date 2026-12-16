package collector

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
	"github.com/xsaveopt/intel_gpu_exporter/internal/sysutil"
)

type Memory struct {
	gpus []discovery.GPU

	// DevRoot is the /dev mountpoint used to open i915 render nodes.
	DevRoot      string
	queryRegions func(ctx context.Context, node, devNumberPath string) ([]memRegion, error)
	regionLocks  map[string]*sync.Mutex

	lmemTotal   *prometheus.Desc
	vramTotal   *prometheus.Desc
	regionTotal *prometheus.Desc
	regionFree  *prometheus.Desc
}

func NewMemory(gpus []discovery.GPU) *Memory {
	locks := make(map[string]*sync.Mutex)
	for _, gpu := range gpus {
		if gpu.Driver == discovery.DriverI915 {
			locks[gpu.DevicePath] = new(sync.Mutex)
		}
	}
	return &Memory{
		gpus:         gpus,
		DevRoot:      "/dev",
		queryRegions: queryI915MemRegions,
		regionLocks:  locks,
		regionTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, "memory", "region_total_bytes"),
			"i915 memory region size (DRM_I915_QUERY_MEMORY_REGIONS probed_size); local* is VRAM.",
			append(CommonLabels(), "region"), nil,
		),
		regionFree: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, "memory", "region_free_bytes"),
			"Unallocated bytes in an i915 device-local memory region. May equal the total on older kernels or without CAP_PERFMON or CAP_SYS_ADMIN.",
			append(CommonLabels(), "region"), nil,
		),
		lmemTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, "memory", "lmem_total_bytes"),
			"Total local memory exposed by /sys/class/drm/cardN/lmem_total_bytes (discrete cards).",
			CommonLabels(), nil,
		),
		vramTotal: prometheus.NewDesc(
			prometheus.BuildFQName(Namespace, "memory", "vram_total_bytes"),
			"Physical VRAM size from xe sysfs (tile-level).",
			append(CommonLabels(), "tile"), nil,
		),
	}
}

func (c *Memory) Name() string { return "memory" }

func (c *Memory) Available(gpus []discovery.GPU) bool { return len(gpus) > 0 }

func (c *Memory) Update(ctx context.Context, ch chan<- prometheus.Metric) error {
	var errs []error
	for _, g := range c.gpus {
		if ctx.Err() != nil {
			break
		}
		base := LabelValues(g)
		if v, err := sysutil.ReadFloat64(filepath.Join(g.DRMPath, "lmem_total_bytes")); err == nil {
			ch <- prometheus.MustNewConstMetric(c.lmemTotal, prometheus.GaugeValue, v, base...)
		}
		for _, tile := range g.Tiles {
			if tile.Path == "" || tile.Path == g.DevicePath {
				continue
			}
			if v, err := sysutil.ReadFloat64(filepath.Join(tile.Path, "physical_vram_size_bytes")); err == nil {
				ch <- prometheus.MustNewConstMetric(c.vramTotal, prometheus.GaugeValue, v,
					append(base, itoa(tile.Index))...)
			}
		}
	}
	for _, g := range c.gpus {
		if ctx.Err() != nil {
			break
		}
		if g.Driver == discovery.DriverI915 {
			if err := c.emitI915Regions(ctx, g, LabelValues(g), ch); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(append(errs, ctx.Err())...)
}

func (c *Memory) emitI915Regions(ctx context.Context, g discovery.GPU, base []string, ch chan<- prometheus.Metric) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	node, devNumberPath, err := renderNode(c.DevRoot, g.DevicePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: locate i915 render node: %w", g.Card, err)
	}
	lock := c.regionLocks[g.DevicePath]
	if !lock.TryLock() {
		return fmt.Errorf("%s (%s): i915 memory region query still in progress", g.Card, node)
	}
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	// Opening the render node can resume a runtime-suspended i915 GPU.
	status, _ := sysutil.ReadString(filepath.Join(g.DevicePath, "power", "runtime_status"))
	if status == "suspended" || status == "suspending" {
		return nil
	}
	regions, err := c.queryRegions(ctx, node, devNumberPath)
	if errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s (%s): query i915 memory regions: %w", g.Card, node, err)
	}
	for _, r := range regions {
		lv := append(append([]string{}, base...), r.name())
		ch <- prometheus.MustNewConstMetric(c.regionTotal, prometheus.GaugeValue, float64(r.Probed), lv...)
		if r.Class == i915MemoryClassDevice {
			ch <- prometheus.MustNewConstMetric(c.regionFree, prometheus.GaugeValue, float64(r.Unallocated), lv...)
		}
	}
	return nil
}
