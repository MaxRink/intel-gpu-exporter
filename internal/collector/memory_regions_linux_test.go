package collector

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestQueryI915MemRegionsVerifiesOpenedDevice(t *testing.T) {
	dir := t.TempDir()
	node, dev := filepath.Join(dir, "renderD128"), filepath.Join(dir, "dev")
	if err := os.Symlink("/dev/null", node); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{"dev": "226:128\n"})
	if _, err := queryI915MemRegions(t.Context(), filepath.Join(dir, "renderD129"), dev); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("missing node: got %v, want unsupported", err)
	}
	if _, err := queryI915MemRegions(t.Context(), node, dev); err == nil ||
		!strings.Contains(err.Error(), "does not match sysfs") {
		t.Fatalf("mismapped node: got %v, want device-number mismatch", err)
	}

	var st unix.Stat_t
	if err := unix.Stat("/dev/null", &st); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, map[string]string{
		"dev": fmt.Sprintf("%d:%d\n", unix.Major(st.Rdev), unix.Minor(st.Rdev)),
	})
	if _, err := queryI915MemRegions(t.Context(), node, dev); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("matching node without a DRM ioctl: got %v, want unsupported", err)
	}
}
