package harmony

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/providers"
)

func (p *Provider) runnerDiagnosticDir(r contracts.PreparationRecord) string {
	return filepath.Join(providers.PreparationDir(p.Registry, r), "runner-diagnostics")
}

func writeRunnerReceipt(path string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".receipt-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (p *Provider) startRunner(r contracts.PreparationRecord, args []string) error {
	dir := p.runnerDiagnosticDir(r)
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	out, err := os.OpenFile(filepath.Join(dir, "stdout.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	diagnostic, err := os.OpenFile(filepath.Join(dir, "stderr.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.Join(err, out.Close())
	}
	save := func() error {
		// StartObserved invokes this only after Wait has drained both streams.
		outErr := errors.Join(out.Sync(), out.Close())
		diagnosticErr := errors.Join(diagnostic.Sync(), diagnostic.Close())
		return errors.Join(outErr, diagnosticErr)
	}
	if err = p.Registry.Processes.StartObserved(providers.ProcessKey(r), p.Tool, args, out, diagnostic,
		func(error) error { return save() }); err != nil {
		return errors.Join(err, save())
	}
	return nil
}

// Closing hdc only detaches the shell. Ask the exact aa test invocation
// to finish while its SDK bridge, editor service and native forward still exist.
func (p *Provider) stopRunner(ctx context.Context, service *editorCaptureService) error {
	if service.launcher == "" {
		return nil
	}
	exit := providers.LauncherExit(p.Registry.Processes.ExitSignal(service.launcher))
	var err error
	if service.runnerPort != 0 && !exit.Closed() {
		err = p.finishTest(ctx, service)
		if err == nil {
			select {
			case <-exit:
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
	}
	// Keep the launch receipt until release. A replacement can fail after
	// stopping the runner but before confirming closure of its UiTest bridge.
	return errors.Join(err, p.Registry.Processes.StopAndWait(ctx, service.launcher))
}

type runnerIdentity struct {
	DeviceID      string `json:"deviceId"`
	PreparationID string `json:"preparationId"`
}

func (p *Provider) finishTest(ctx context.Context, service *editorCaptureService) error {
	rows, err := p.proxyInventory(ctx, service.route.target)
	if err != nil {
		return err
	}
	port := strconv.Itoa(service.runnerPort)
	present, err := streamForwardPresent(rows, service.route.target, "tcp:"+port, "tcp:"+strconv.Itoa(providers.HarmonyNativeDevicePort))
	if err != nil {
		return err
	}
	if !present {
		return errors.New("HARMONY_RUNNER_FORWARD_MISSING")
	}
	identity := runnerIdentity{DeviceID: service.device.DeviceID, PreparationID: service.preparationID}
	raw, err := json.Marshal(identity)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/v2/runner/close", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{DisableKeepAlives: true}
	client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	var result runnerIdentity
	reply, err := io.ReadAll(io.LimitReader(response.Body, 4096))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || json.Unmarshal(reply, &result) != nil || result != identity {
		return errors.New("HARMONY_RUNNER_RELEASE_UNCONFIRMED")
	}
	return nil
}
