package collector

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xsaveopt/intel_gpu_exporter/internal/discovery"
)

func TestMemoryUpdateDiscreteLmem(t *testing.T) {
	g := i915GPU(t, map[string]string{"lmem_total_bytes": "17179869184\n"}, nil)
	assertSamples(t, NewMemory([]discovery.GPU{g}), []string{
		`intel_gpu_memory_lmem_total_bytes{` + i915Labels + `} 1.7179869184e+10`,
	})
}

func TestMemoryUpdateXeTiles(t *testing.T) {
	g := xeGPU(t, 2, 1, nil, map[string]string{
		"tile0/physical_vram_size_bytes": "8589934592\n",
		"tile1/physical_vram_size_bytes": "8589934592\n",
	})
	assertSamples(t, NewMemory([]discovery.GPU{g}), []string{
		`intel_gpu_memory_vram_total_bytes{` + xeLabels + `,tile="0"} 8.589934592e+09`,
		`intel_gpu_memory_vram_total_bytes{` + xeLabels + `,tile="1"} 8.589934592e+09`,
	})
}

func TestMemoryUpdateSkipsSyntheticTile(t *testing.T) {
	g := i915GPU(t, nil, map[string]string{"physical_vram_size_bytes": "1234\n"})
	if got := samples(t, NewMemory([]discovery.GPU{g})); len(got) != 0 {
		t.Errorf("got %v, want no samples for a tile aliased to the device path", got)
	}
}

func TestMemoryUpdateIntegratedGPU(t *testing.T) {
	g := i915GPU(t, nil, nil)
	if got := samples(t, NewMemory([]discovery.GPU{g})); len(got) != 0 {
		t.Errorf("got %v, want no samples on an integrated GPU", got)
	}
}

func TestMemoryAvailable(t *testing.T) {
	c := NewMemory(nil)
	if c.Name() != "memory" {
		t.Errorf("Name = %q", c.Name())
	}
	if c.Available(nil) {
		t.Error("Available should be false without GPUs")
	}
	if !c.Available([]discovery.GPU{{Card: "card0"}}) {
		t.Error("Available should be true with a GPU present")
	}
}

func TestParseI915MemRegions(t *testing.T) {
	b := make([]byte, i915QueryHeaderSize+2*i915MemoryRegionInfoSize)
	binary.LittleEndian.PutUint32(b[0:4], 2)
	r0 := b[i915QueryHeaderSize:]
	binary.LittleEndian.PutUint64(r0[8:16], 64<<30)
	binary.LittleEndian.PutUint64(r0[16:24], 32<<30)
	r1 := b[i915QueryHeaderSize+i915MemoryRegionInfoSize:]
	binary.LittleEndian.PutUint16(r1[0:2], 1)
	binary.LittleEndian.PutUint64(r1[8:16], 6<<30)
	binary.LittleEndian.PutUint64(r1[16:24], 5<<30)
	got, err := parseI915MemRegions(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].name() != "system0" || got[1].name() != "local0" ||
		got[1].Probed != 6<<30 || got[1].Unallocated != 5<<30 {
		t.Errorf("got %+v", got)
	}
	if _, err := parseI915MemRegions(b[:20]); err == nil {
		t.Error("truncated buffer should fail")
	}
	for _, bogus := range []uint32{0xffffffff, 0x80000000, 0x01745d18} {
		hdr := make([]byte, i915QueryHeaderSize)
		binary.LittleEndian.PutUint32(hdr[0:4], bogus)
		if _, err := parseI915MemRegions(hdr); err == nil {
			t.Errorf("region count %#x with header-only buffer should fail", bogus)
		}
	}
}

func TestQueryI915MemRegionsWithRejectsInvalidLength(t *testing.T) {
	for _, length := range []int32{0, i915QueryHeaderSize - 1, maxI915QueryBytes + 1} {
		if _, err := queryI915MemRegionsWith(func(item *i915QueryItem) error {
			if item.DataPtr != 0 {
				t.Fatal("invalid probe length reached the fetch ioctl")
			}
			item.Length = length
			return nil
		}); err == nil {
			t.Errorf("probe length %d should return an error without panicking", length)
		}
	}

	calls := 0
	if _, err := queryI915MemRegionsWith(func(item *i915QueryItem) error {
		calls++
		if calls == 1 {
			item.Length = i915QueryHeaderSize + i915MemoryRegionInfoSize
			return nil
		}
		item.Length = 0
		return nil
	}); err == nil {
		t.Error("second ioctl returning zero length should fail")
	}
}

func TestMemoryUpdateI915Regions(t *testing.T) {
	g := i915GPU(t, nil, nil)
	g.DevicePath += "["
	writeFiles(t, g.DevicePath, map[string]string{"drm/renderD128/dev": "226:128\n"})
	c := NewMemory([]discovery.GPU{g})
	c.DevRoot = "/fake"
	c.queryRegions = func(_ context.Context, node, devNumberPath string) ([]memRegion, error) {
		if node != "/fake/dri/renderD128" || !strings.HasSuffix(devNumberPath, "/drm/renderD128/dev") {
			t.Errorf("unexpected render node mapping: %q, %q", node, devNumberPath)
		}
		return []memRegion{
			{Class: 1, Probed: 6 << 30, Unallocated: 4 << 30},
			{Class: 0, Probed: 8 << 30, Unallocated: 8 << 30},
		}, nil
	}
	assertSamples(t, c, []string{
		`intel_gpu_memory_region_free_bytes{` + i915Labels + `,region="local0"} 4.294967296e+09`,
		`intel_gpu_memory_region_total_bytes{` + i915Labels + `,region="local0"} 6.442450944e+09`,
		`intel_gpu_memory_region_total_bytes{` + i915Labels + `,region="system0"} 8.589934592e+09`,
	})
}

func TestMemoryUpdateReportsUnexpectedQueryFailuresWithoutDroppingSysfs(t *testing.T) {
	g := i915GPU(t, map[string]string{"lmem_total_bytes": "1024\n"}, map[string]string{"drm/renderD128/dev": "226:128\n"})
	c := NewMemory([]discovery.GPU{g})
	c.DevRoot = "/fake"
	for _, queryErr := range []error{os.ErrPermission, errors.ErrUnsupported} {
		c.queryRegions = func(context.Context, string, string) ([]memRegion, error) { return nil, queryErr }
		ch := make(chan prometheus.Metric, 4)
		err := c.Update(t.Context(), ch)
		if errors.Is(queryErr, errors.ErrUnsupported) {
			if err != nil {
				t.Fatalf("unsupported query returned %v", err)
			}
		} else if !errors.Is(err, queryErr) || !strings.Contains(err.Error(), g.Card+" (/fake/dri/renderD128)") {
			t.Fatalf("error = %v, want card and node context for %v", err, queryErr)
		}
		if len(ch) != 1 {
			t.Fatalf("expected one sysfs metric despite query error %v, got %d", queryErr, len(ch))
		}
	}
}

func TestMemoryUpdateDoesNotOpenSuspendedGPU(t *testing.T) {
	for _, status := range []string{"suspended", "suspending"} {
		t.Run(status, func(t *testing.T) {
			g := i915GPU(t, map[string]string{"lmem_total_bytes": "1024\n"}, map[string]string{
				"drm/renderD128/dev":   "226:128\n",
				"power/runtime_status": status + "\n",
			})
			c := NewMemory([]discovery.GPU{g})
			c.queryRegions = func(context.Context, string, string) ([]memRegion, error) {
				t.Fatal("collector attempted to open a sleeping GPU")
				return nil, nil
			}
			assertSamples(t, c, []string{`intel_gpu_memory_lmem_total_bytes{` + i915Labels + `} 1024`})
		})
	}
}

func TestMemoryUpdateLimitsQueriesPerGPUAndStopsOnCancellation(t *testing.T) {
	g1 := i915GPU(t, nil, map[string]string{"drm/renderD128/dev": "226:128\n"})
	g2 := i915GPU(t, nil, map[string]string{"drm/renderD129/dev": "226:129\n"})
	xe := xeGPU(t, 1, 1, nil, map[string]string{"tile0/physical_vram_size_bytes": "1024\n"})
	c := NewMemory([]discovery.GPU{g1, g2, xe})
	started, release := make(chan struct{}), make(chan struct{})
	firstNode := "/dev/dri/renderD128"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.queryRegions = func(queryCtx context.Context, node, _ string) ([]memRegion, error) {
		if queryCtx.Err() != nil {
			t.Errorf("called query for %s after scrape was canceled", node)
		}
		if node == firstNode {
			if queryCtx != ctx {
				t.Error("overlapping query for the same GPU")
				return nil, nil
			}
			close(started)
			<-release
		} else if queryCtx == ctx {
			t.Error("expired scrape queried the second GPU")
		}
		return nil, nil
	}
	ch := make(chan prometheus.Metric, 4)
	done := make(chan error, 1)
	go func() { done <- c.Update(ctx, ch) }()
	<-started
	if len(ch) != 1 {
		t.Errorf("expected the Xe sysfs metric before the first ioctl, got %d", len(ch))
	}
	err := c.Update(t.Context(), ch)
	if err == nil || !strings.Contains(err.Error(), firstNode) {
		t.Errorf("second scrape should report the busy GPU, got %v", err)
	}
	cancel()
	close(release)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("first scrape error = %v, want canceled", err)
	}
}
