package harmony

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/vilox-io/vilox-device/contracts"
)

// The caller holds the preparation across one publication or WLAN change.
// The provider map lock is never held across HDC or listener shutdown.
func (p *Provider) lockPreparation(deviceID, preparationID, target string) (*editorCaptureService, error) {
	p.editorMu.Lock()
	service := p.editorServices[preparationID]
	p.editorMu.Unlock()
	if service == nil || service.device.DeviceID != deviceID || service.route.target != target {
		return nil, errors.New("HARMONY_EDITOR_BINDING_INVALID")
	}
	service.mu.Lock()
	if service.closed {
		service.mu.Unlock()
		return nil, errors.New("HARMONY_EDITOR_BINDING_INVALID")
	}
	return service, nil
}

func (p *Provider) publishPreparedRoutes(ctx context.Context, d contracts.Device) error {
	service, err := p.lockPreparation(d.DeviceID, d.PreparationID, d.DebugTarget)
	if err != nil {
		return err
	}
	defer service.mu.Unlock()
	if err := p.PublishHarmonyForwards(ctx, d); err != nil {
		return err
	}
	if !service.editorPublished {
		return errors.New("HARMONY_EDITOR_BINDING_INVALID")
	}
	_, err = p.publishReverse(ctx, service.route, true)
	return err
}

func (p *Provider) removeBridgeMaterial(ctx context.Context, service *editorCaptureService) error {
	if err := p.verifyWLANPhone(ctx, service.device); err != nil {
		return err
	}
	if _, err := p.runShellScript(ctx, service.device, "rm -f "+word(service.material)); err != nil {
		return err
	}
	service.material = ""
	return nil
}

func (p *Provider) releaseBridge(ctx context.Context, service *editorCaptureService) error {
	err := p.closeBridge(ctx, service.route.target, *service.bridge)
	if !errors.Is(err, errBridgeForwardMissing) || service.device.Kind != "simulator" {
		return err
	}
	// A missing forward on a connected device is still a cleanup failure.
	// Check the exact HDC target without performing discovery or reconnecting.
	state, inventoryErr := p.hdcTCPTargetState(ctx, service.route.target)
	if state != "Offline" && !errors.Is(inventoryErr, errNoTCPTarget) {
		return errors.Join(err, inventoryErr)
	}
	if !p.simulatorListenerGone(ctx, service.route.target) {
		return err
	}
	slog.WarnContext(ctx, "Harmony simulator gone, UiTest close unconfirmed", "deviceId", service.device.DeviceID, "preparationId", service.preparationID)
	return nil
}

// ReleasePreparation ends only this preparation. A delayed workspace detach
// must not close a newer session on the same device.
func (p *Provider) ReleasePreparation(ctx context.Context, deviceID, preparationID string) error {
	p.editorMu.Lock()
	service := p.editorServices[preparationID]
	if service == nil || service.device.DeviceID != deviceID {
		p.editorMu.Unlock()
		return nil
	}
	delete(p.editorServices, preparationID)
	p.editorMu.Unlock()

	service.mu.Lock()
	defer service.mu.Unlock()
	service.closed = true
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	result := p.stopRunner(stop, service)
	service.cancel()
	if err := service.server.Shutdown(stop); err != nil {
		result = errors.Join(result, err, service.server.Close())
	}
	// The extension must receive its preparation-specific close before the
	// exact host forward it listens through is removed.
	if service.bridge != nil {
		result = errors.Join(result, p.releaseBridge(stop, service))
	}
	if service.material != "" {
		result = errors.Join(result, p.removeBridgeMaterial(stop, service))
	}
	if service.editorPublished {
		result = errors.Join(result, p.removeReverse(stop, service.route))
	}
	return result
}

func (p *Provider) Close(ctx context.Context) error {
	p.editorMu.Lock()
	services := make([]*editorCaptureService, 0, len(p.editorServices))
	for _, service := range p.editorServices {
		services = append(services, service)
	}
	p.editorMu.Unlock()
	var result error
	for _, service := range services {
		result = errors.Join(result, p.ReleasePreparation(ctx, service.device.DeviceID, service.preparationID))
	}
	return errors.Join(result, p.ReleaseHarmonyForwards(ctx))
}
