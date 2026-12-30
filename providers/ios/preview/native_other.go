//go:build !darwin || !cgo

package preview

import (
	"context"
	"errors"
)

func AuthStatus() int {
	return 0
}

func Run(context.Context, string, string) error {
	return errors.New("DEVICE_PREVIEW_UNSUPPORTED")
}
