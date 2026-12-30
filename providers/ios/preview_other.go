//go:build !darwin

package ios

import (
	"context"
	"errors"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/providers"
)

func (p *Provider) SupportsVideo(contracts.Device) bool {
	return false
}

func (p *Provider) Video(context.Context, contracts.Device, string) (*providers.VideoReader, error) {
	return nil, errors.New("DEVICE_PREVIEW_UNSUPPORTED")
}
