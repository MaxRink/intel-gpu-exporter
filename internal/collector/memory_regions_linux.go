package collector

import (
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const drmIoctlI915Query = 0xC0106479 // _IOWR('d', 0x40+0x39, struct drm_i915_query)

type i915Query struct {
	NumItems uint32
	Flags    uint32
	ItemsPtr uint64
}

func i915QueryIoctl(fd int, item *i915QueryItem) error {
	q := i915Query{NumItems: 1, ItemsPtr: uint64(uintptr(unsafe.Pointer(item)))}
	var errno unix.Errno
	for {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), drmIoctlI915Query, uintptr(unsafe.Pointer(&q)))
		if errno != unix.EINTR {
			break
		}
	}
	runtime.KeepAlive(item)
	if errno != 0 {
		return errno
	}
	if item.Length < 0 {
		return fmt.Errorf("i915 query failed: %d", item.Length)
	}
	return nil
}

// queryI915MemRegions opens a DRM node and asks i915 for its memory regions.
// Render nodes allow this ioctl; no DRM master is needed.
func queryI915MemRegions(node string) ([]memRegion, error) {
	fd, err := unix.Open(node, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	return queryI915MemRegionsWith(func(item *i915QueryItem) error {
		return i915QueryIoctl(fd, item)
	})
}
