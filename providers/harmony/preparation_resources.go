package harmony

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/providers"
	"github.com/vilox-io/vilox-device/proxyroute"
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

// After a cold boot the same simulator can be online again while the
// previous host launcher, both device listeners and all its routes are gone.
// The caller holds service.mu. Recheck hardware before accepting the absence
// of device resources: HDC may have assigned the port to another simulator.
func (p *Provider) simulatorBridgeGone(ctx context.Context, service *editorCaptureService, ports map[int]bool, rows []proxyroute.Mapping) (bool, error) {
	if service.device.Kind != "simulator" || service.bridge == nil || service.launcher == "" ||
		!providers.LauncherExit(p.Registry.Processes.ExitSignal(service.launcher)).Closed() ||
		ports[providers.HarmonyNativeDevicePort] || ports[providers.HarmonyUiTestDevicePort] {
		return false, nil
	}
	native := "tcp:" + strconv.Itoa(providers.HarmonyNativeDevicePort)
	bridge := "tcp:" + strconv.Itoa(providers.HarmonyUiTestDevicePort)
	for _, row := range rows {
		if row.Target != service.route.target {
			continue
		}
		if row.Direction == "reverse" && row.First == service.route.deviceNode ||
			row.Direction == "forward" && (row.Second == native || row.Second == bridge) {
			return false, nil
		}
	}
	udid, err := p.hardwareIdentity(ctx, service.device)
	if err != nil {
		return false, err
	}
	if service.device.PlatformIdentityRef != "harmony:"+udid {
		return false, errors.New("HARMONY_HARDWARE_IDENTITY_REQUIRED")
	}
	raw, err := p.runShellScript(ctx, service.device, "ps -ef")
	if err != nil {
		return false, err
	}
	header, processes, ok := strings.Cut(string(raw), "\n")
	columns := strings.Fields(header)
	if !ok || len(columns) < 3 || columns[1] != "PID" || columns[2] != "PPID" || strings.TrimSpace(processes) == "" {
		return false, errors.New("HARMONY_UITEST_PROCESS_INVENTORY_INVALID")
	}
	return !strings.Contains(processes, service.preparationID), nil
}

func (p *Provider) releaseBridge(ctx context.Context, service *editorCaptureService) error {
	rows, err := p.proxyInventory(ctx, service.route.target)
	if err != nil {
		return err
	}
	err = closeBridge(ctx, rows, service.route.target, *service.bridge)
	if !errors.Is(err, errBridgeForwardMissing) || service.device.Kind != "simulator" {
		return err
	}
	// A missing forward alone cannot establish that the bridge is gone.
	state, inventoryErr := p.hdcTCPTargetState(ctx, service.route.target)
	if state == "Connected" && validateDeviceIdentity(service.device) == nil {
		ports, portErr := p.editorPorts(ctx, service.device)
		if portErr != nil {
			return errors.Join(err, portErr)
		}
		gone, checkErr := p.simulatorBridgeGone(ctx, service, ports, rows)
		if !gone {
			return errors.Join(err, checkErr)
		}
		return nil
	}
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
	service.launcher = ""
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
