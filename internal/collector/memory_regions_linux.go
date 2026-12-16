package collector

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/xsaveopt/intel_gpu_exporter/internal/sysutil"
)

const drmIoctlI915Query = 0xC0106479 // _IOWR('d', 0x40+0x39, struct drm_i915_query)

type i915Query struct {
	NumItems uint32
	Flags    uint32
	ItemsPtr uint64
}

func i915QueryIoctl(fd int, item *i915QueryItem) error {
	var pin runtime.Pinner
	pin.Pin(item)
	defer pin.Unpin()
	q := i915Query{NumItems: 1, ItemsPtr: uint64(uintptr(unsafe.Pointer(item)))}
	var errno unix.Errno
	for {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), drmIoctlI915Query, uintptr(unsafe.Pointer(&q)))
		if errno != unix.EINTR {
			break
		}
	}
	if errno != 0 {
		return errno
	}
	if item.Length < 0 {
		return unix.Errno(-int64(item.Length))
	}
	return nil
}

// queryI915MemRegions opens a DRM node and asks i915 for its memory regions.
// Render nodes allow this ioctl; no DRM master is needed.
func queryI915MemRegions(ctx context.Context, node, devNumberPath string) ([]memRegion, error) {
	expected, err := sysutil.ReadString(devNumberPath)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fd, err := unix.Open(node, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, errors.ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return nil, fmt.Errorf("not a character device")
	}
	actual := fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))
	if actual != expected {
		return nil, fmt.Errorf("device number %s does not match sysfs %s", actual, expected)
	}
	return queryI915MemRegionsWith(func(item *i915QueryItem) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := i915QueryIoctl(fd, item)
		if item.DataPtr == 0 &&
			(errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) ||
				errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EOPNOTSUPP)) {
			return errors.ErrUnsupported
		}
		return err
	})
}
