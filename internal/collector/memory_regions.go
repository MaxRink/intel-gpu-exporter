package collector

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"
)

type i915QueryItem struct {
	QueryID uint64
	Length  int32
	Flags   uint32
	DataPtr uint64
}

// i915 memory region as reported by DRM_IOCTL_I915_QUERY / DRM_I915_QUERY_MEMORY_REGIONS.
type memRegion struct {
	Class, Instance uint16
	Probed          uint64 // total bytes
	Unallocated     uint64 // device-local free bytes; may equal Probed on older kernels or without CAP_PERFMON or CAP_SYS_ADMIN
}

func (r memRegion) name() string {
	switch r.Class {
	case 0:
		return fmt.Sprintf("system%d", r.Instance)
	case i915MemoryClassDevice:
		return fmt.Sprintf("local%d", r.Instance)
	}
	return fmt.Sprintf("class%d_%d", r.Class, r.Instance)
}

const (
	drmI915QueryMemRegions   = 4
	i915MemoryClassDevice    = 1
	i915QueryHeaderSize      = 16 // num_regions + rsvd[3]
	i915MemoryRegionInfoSize = 88 // class, instance, rsvd0, probed, unallocated, rsvd1[8]
	maxI915QueryBytes        = i915QueryHeaderSize + 256*i915MemoryRegionInfoSize
)

// parseI915MemRegions decodes a drm_i915_query_memory_regions buffer (little endian).
func parseI915MemRegions(b []byte) ([]memRegion, error) {
	if len(b) < i915QueryHeaderSize {
		return nil, errors.New("short memory regions buffer")
	}
	n := binary.LittleEndian.Uint32(b[0:4])
	maxRegions := uint64((len(b) - i915QueryHeaderSize) / i915MemoryRegionInfoSize)
	if uint64(n) > maxRegions {
		return nil, fmt.Errorf("memory regions buffer too short for %d regions", n)
	}
	count := int(n)
	out := make([]memRegion, 0, count)
	for i := 0; i < count; i++ {
		r := b[i915QueryHeaderSize+i*i915MemoryRegionInfoSize:]
		out = append(out, memRegion{
			Class:       binary.LittleEndian.Uint16(r[0:2]),
			Instance:    binary.LittleEndian.Uint16(r[2:4]),
			Probed:      binary.LittleEndian.Uint64(r[8:16]),
			Unallocated: binary.LittleEndian.Uint64(r[16:24]),
		})
	}
	return out, nil
}

func queryI915MemRegionsWith(ioctl func(*i915QueryItem) error) ([]memRegion, error) {
	item := i915QueryItem{QueryID: drmI915QueryMemRegions}
	if err := ioctl(&item); err != nil {
		return nil, err
	}
	if item.Length < i915QueryHeaderSize || item.Length > maxI915QueryBytes {
		return nil, fmt.Errorf("i915 memory regions query returned invalid length %d", item.Length)
	}
	buf := make([]byte, item.Length)
	var pin runtime.Pinner
	pin.Pin(&buf[0])
	defer pin.Unpin()
	item.DataPtr = uint64(uintptr(unsafe.Pointer(&buf[0])))
	err := ioctl(&item)
	if err != nil {
		return nil, err
	}
	if item.Length < i915QueryHeaderSize || int(item.Length) > len(buf) {
		return nil, fmt.Errorf("i915 memory regions query returned invalid length %d", item.Length)
	}
	return parseI915MemRegions(buf[:item.Length])
}

// renderNode returns the render node and its sysfs device-number path.
func renderNode(devRoot, devicePath string) (node, devNumberPath string, err error) {
	dir := filepath.Join(devicePath, "drm")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", err
	}
	for _, entry := range entries {
		if name := entry.Name(); strings.HasPrefix(name, "renderD") {
			return filepath.Join(devRoot, "dri", name), filepath.Join(dir, name, "dev"), nil
		}
	}
	return "", "", os.ErrNotExist
}
