//go:build !linux

package collector

import (
	"context"
	"errors"
)

func queryI915MemRegions(context.Context, string, string) ([]memRegion, error) {
	return nil, errors.ErrUnsupported
}
