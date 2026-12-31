package harmony

import (
	"archive/zip"
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/errs"
	"github.com/vilox-io/vilox-device/providers"
)

var uiTestPreparationID = regexp.MustCompile(`^prepare_[0-9a-f]{32}$`)

func uiTestBridgeName(r contracts.PreparationRecord) (string, error) {
	if !uiTestPreparationID.MatchString(r.PreparationID) {
		return "", errors.New("HARMONY_UITEST_BRIDGE_OWNER_INVALID")
	}
	return "vilox-uitest-" + r.PreparationID + ".so", nil
}

func (p *Provider) uiTestBridgeArchitecture(ctx context.Context, d contracts.Device) (string, error) {
	raw, err := p.shell(ctx, d, []string{"uname", "-m"})
	if err != nil {
		return "", err
	}
	switch strings.TrimSpace(string(raw)) {
	case "aarch64":
		return "arm64", nil
	case "x86_64":
		return "x86_64", nil
	default:
		return "", errors.New("HARMONY_UITEST_BRIDGE_ARCHITECTURE_INVALID")
	}
}

func uiTestBridgeArtifact(path, architecture string) ([]byte, error) {
	if architecture != "arm64" && architecture != "x86_64" {
		return nil, errors.New("HARMONY_UITEST_BRIDGE_ARCHITECTURE_INVALID")
	}
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	var source *zip.File
	for _, file := range archive.File {
		if file.Name == "resources/rawfile/vilox-uitest-bridge-"+architecture+".so" {
			if source != nil {
				return nil, errors.New("HARMONY_UITEST_BRIDGE_DUPLICATE")
			}
			source = file
		}
	}
	if source == nil || source.UncompressedSize64 < 64 || source.UncompressedSize64 > 16<<20 {
		return nil, errors.New("HARMONY_UITEST_BRIDGE_ARTIFACT_REQUIRED")
	}
	reader, err := source.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, 16<<20+1))
	if err != nil || uint64(len(raw)) != source.UncompressedSize64 {
		return nil, errors.New("HARMONY_UITEST_BRIDGE_SNAPSHOT_FAILED")
	}
	object, err := elf.NewFile(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer object.Close()
	if object.Class != elf.ELFCLASS64 || object.Type != elf.ET_DYN || architecture == "arm64" && object.Machine != elf.EM_AARCH64 || architecture == "x86_64" && object.Machine != elf.EM_X86_64 {
		return nil, errors.New("HARMONY_UITEST_BRIDGE_ELF_ARCHITECTURE_MISMATCH")
	}
	return raw, nil
}

func (p *Provider) installUiTestBridge(ctx context.Context, r contracts.PreparationRecord, index int, service *editorCaptureService) (providers.PreparationResult, error) {
	name, err := uiTestBridgeName(r)
	if err != nil {
		return providers.PreparationResult{}, err
	}
	raw, err := uiTestBridgeArtifact(providers.Parameter(r, "artifact"), providers.BindingString(r, "harmonyUiTestArchitecture"))
	if err != nil {
		return providers.PreparationResult{}, err
	}
	path := filepath.Join(providers.PreparationDir(p.Registry, r), "uitest-bridge.so")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return providers.PreparationResult{}, err
	}
	defer os.Remove(path)
	count, copyErr := file.Write(raw)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil || count != len(raw) {
		return providers.PreparationResult{}, errors.New("HARMONY_UITEST_BRIDGE_SNAPSHOT_FAILED")
	}
	// A cancelled transfer can leave a partial file at this preparation's path.
	service.material = "/data/local/tmp/" + name
	output, err := providers.Run(ctx, providers.Command{Tool: p.Tool, Args: []string{"-t", r.BaseDevice.DebugTarget, "file", "send", path, service.material}})
	if err != nil {
		return providers.PreparationResult{}, err
	}
	if bytes.Contains(output, []byte("[Fail]")) {
		return providers.PreparationResult{}, errors.New("HARMONY_UITEST_BRIDGE_UPLOAD_REFUSED")
	}
	return providers.PreparationResult{Resources: providers.FinishedResources(r, index)}, nil
}

type uiTestBridge struct {
	preparationID string
	port          int
}

func uiTestBridgeFor(r contracts.PreparationRecord) (uiTestBridge, error) {
	port := providers.BindingInt(r, "harmonyUiTestForwardPort")
	if port < 1024 || port > 65535 {
		return uiTestBridge{}, errors.New("HARMONY_UITEST_BRIDGE_BINDING_REQUIRED")
	}
	return uiTestBridge{preparationID: r.PreparationID, port: port}, nil
}

func uiTestBridgeRequest(ctx context.Context, bridge uiTestBridge, operation string) error {
	method := http.MethodGet
	if operation == "close" {
		method = http.MethodPost
	} else if operation != "hello" {
		return errors.New("HARMONY_UITEST_BRIDGE_OPERATION_INVALID")
	}
	request, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d/%s/%s", bridge.port, bridge.preparationID, operation), nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("HARMONY_UITEST_BRIDGE_UNAVAILABLE")
	}
	return nil
}

func uiTestBridgeStartFailure(code string, cause error) (providers.PreparationResult, error) {
	if code == "" {
		code = errs.CodeOf(cause)
		if code == "" {
			code = "HARMONY_UITEST_BRIDGE_START_FAILED"
		}
	}
	return providers.PreparationResult{}, &providers.PrepareError{Code: code, Cause: cause}
}

func (p *Provider) startUiTestBridge(ctx context.Context, r contracts.PreparationRecord, index int, service *editorCaptureService) (providers.PreparationResult, error) {
	name, err := uiTestBridgeName(r)
	if err != nil {
		return providers.PreparationResult{}, err
	}
	bridge, err := uiTestBridgeFor(r)
	if err != nil {
		return providers.PreparationResult{}, err
	}
	ready, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.closePreviousRunner(ready, service, bridge.port); err != nil {
		return uiTestBridgeStartFailure("HARMONY_UITEST_BRIDGE_STALE_DAEMON", err)
	}
	// The close path embeds our preparation ID. Never shut down a daemon
	// discovered by name or belonging to an earlier host process.
	service.bridge = &bridge
	if _, err := p.shell(ctx, r.BaseDevice, []string{"uitest", "start-daemon", "singleness", "--extension-name", name, r.PreparationID, "37192"}); err != nil {
		return uiTestBridgeStartFailure("", err)
	}
	for {
		if err := uiTestBridgeRequest(ready, bridge, "hello"); err == nil {
			// Once the extension is loaded, its session owns the mapped code.
			// A simulator can disappear before teardown can reach its filesystem.
			if service.device.Kind == "simulator" {
				if err := p.removeBridgeMaterial(ctx, service); err != nil {
					return uiTestBridgeStartFailure("HARMONY_UITEST_BRIDGE_CLEANUP_FAILED", err)
				}
			}
			return providers.PreparationResult{Resources: providers.FinishedResources(r, index)}, nil
		}
		select {
		case <-ready.Done():
			return uiTestBridgeStartFailure("HARMONY_UITEST_BRIDGE_START_FAILED", ready.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

var errBridgeForwardMissing = errors.New("HARMONY_UITEST_BRIDGE_FORWARD_MISSING")

func (p *Provider) closeBridge(ctx context.Context, target string, bridge uiTestBridge) error {
	rows, err := p.proxyInventory(ctx, target)
	if err != nil {
		return err
	}
	present, err := streamForwardPresent(rows, target, "tcp:"+strconv.Itoa(bridge.port), "tcp:"+strconv.Itoa(providers.HarmonyUiTestDevicePort))
	if err != nil {
		return err
	}
	if !present {
		return errBridgeForwardMissing
	}
	return uiTestBridgeRequest(ctx, bridge, "close")
}

// The extension occupies the single UiTest slot. During replacement the
// previous preparation is still registered until Bind. Close only its known
// daemon through the new verified device route, even if the carrier changed.
func (p *Provider) closePreviousRunner(ctx context.Context, current *editorCaptureService, port int) error {
	p.editorMu.Lock()
	var previous *editorCaptureService
	for _, service := range p.editorServices {
		if service != current && service.device.DeviceID == current.device.DeviceID {
			previous = service
			break
		}
	}
	p.editorMu.Unlock()
	if previous == nil {
		return nil
	}
	previous.mu.Lock()
	defer previous.mu.Unlock()
	if previous.closed {
		return nil
	}
	if err := p.stopRunner(ctx, previous); err != nil {
		return err
	}
	if previous.bridge == nil {
		return nil
	}
	if port == 0 {
		port = previous.bridge.port
	}
	bridge := uiTestBridge{preparationID: previous.preparationID, port: port}
	if err := p.closeBridge(ctx, current.route.target, bridge); err != nil {
		return err
	}
	previous.bridge = nil
	// The HTTP reply precedes OnRun returning and releasing the listener.
	for {
		output, err := p.shell(ctx, current.device, []string{"ps", "-ef"})
		if err != nil {
			return err
		}
		if !strings.Contains(string(output), "vilox-uitest-"+previous.preparationID+".so "+previous.preparationID+" 37192") {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}
