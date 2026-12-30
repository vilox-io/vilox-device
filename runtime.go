// Package device assembles the Vilox device platforms as a standalone
// module: platform providers, the registry that owns their agent processes,
// and the provider child processes themselves.
package device

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/vilox-io/vilox-device/providers"
	"github.com/vilox-io/vilox-device/providers/android"
	"github.com/vilox-io/vilox-device/providers/harmony"
	"github.com/vilox-io/vilox-device/providers/ios"
)

// Runtime is one assembled device platform stack: the registry that owns
// provider agent processes plus the three platform providers.
type Runtime struct {
	Registry  *providers.AgentRegistry
	Platforms map[string]providers.Provider
	Providers []providers.Provider
	harmony   *harmony.Provider
}

// NewRuntime discovers the platform tools and assembles the providers.
// root receives the registry's preparation directory. payloadDir is the
// packaged runtime's root directory; its native artifacts supply the Android
// executor and the unsigned Harmony and iOS executor copies. An empty
// payloadDir leaves executor artifacts to explicit preparation input, and a
// non-empty scrcpy pins the Android executor beside that artifact.
func NewRuntime(root, payloadDir, scrcpy, iosWebInspector string) *Runtime {
	registry := providers.NewRegistry()
	registry.Root = filepath.Join(root, "preparation")
	iosProvider := ios.New(providers.InstalledTool("xcrun"), registry)
	iosProvider.WebInspector = iosWebInspector
	if iosWebInspector != "" {
		candidate := filepath.Join(filepath.Dir(iosWebInspector), "vilox-ios-preview")
		if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
			iosProvider.PreviewHelper = candidate
		}
	} else if payloadDir != "" {
		candidate := filepath.Join(payloadDir, "bin", "vilox-ios-preview")
		if info, statErr := os.Stat(candidate); statErr == nil && info.Mode().IsRegular() {
			iosProvider.PreviewHelper = candidate
		}
	}
	harmonyTool, harmonyToolErr := providers.InstalledToolE("hdc")
	harmonyProvider := harmony.New(harmonyTool, registry)
	harmonyProvider.ToolFailure = harmonyToolErr
	androidTool := providers.InstalledTool("adb")
	androidExecutor := ""
	if payloadDir != "" {
		nativeDir := filepath.Join(payloadDir, "native")
		androidExecutor = filepath.Join(nativeDir, "vilox-device.apk")
		// The Harmony executor ships unsigned; device preparation signs frozen
		// copies with the operator's local DevEco debug material, exactly like
		// the physical iOS Runner's local re-signing path.
		harmonyProvider.ExecutorArtifact = filepath.Join(nativeDir, "harmony", "entry-default-unsigned.hap")
		harmonyProvider.ExecutorTestArtifact = filepath.Join(nativeDir, "harmony", "entry-ohosTest-unsigned.hap")
		iosProvider.ExecutorArtifactSimulator = filepath.Join(nativeDir, "ios-simulator", "vilox-simulator.xctestrun")
		// The physical iOS executor ships unsigned; preparation re-signs one
		// frozen copy with the operator's local material through the packaged
		// brand-runner.py. A payload built --without-ios-physical leaves
		// physical preparation to an explicit artifact, exactly like a bare
		// engine without a payload.
		iosProvider.RunnerBrandScript = filepath.Join(payloadDir, "templates", "ios", "brand-runner.py")
		physical := filepath.Join(nativeDir, "ios-physical", "vilox-physical.xctestrun")
		if info, statErr := os.Stat(physical); statErr == nil && info.Mode().IsRegular() {
			iosProvider.ExecutorArtifactPhysical = physical
		}
	} else if scrcpy != "" {
		androidExecutor = filepath.Join(filepath.Dir(scrcpy), "vilox-device.apk")
	}
	ps := []providers.Provider{android.New(androidTool, registry, androidExecutor), iosProvider, harmonyProvider}
	platforms := map[string]providers.Provider{}
	for _, provider := range ps {
		platforms[provider.Platform()] = provider
	}
	return &Runtime{Registry: registry, Platforms: platforms, Providers: ps, harmony: harmonyProvider}
}

// Close stops every provider child process owned by the registry and closes
// the Harmony provider's open connections.
func (r *Runtime) Close(ctx context.Context) error {
	return errors.Join(r.Registry.Close(ctx), r.harmony.Close(ctx))
}

// List runs one live discovery across every platform provider. Per-provider
// failures ride inside the returned Discovery; an error from a provider joins
// into the returned error only when the whole pass found no device.
func (r *Runtime) List(ctx context.Context) (providers.Discovery, error) {
	devices, failures, err := Discover(ctx, r.Platforms, "", nil)
	return providers.Discovery{Devices: devices, Failures: failureSummaries(failures)}, err
}

func failureSummaries(summaries []DiscoveryFailureSummary) []providers.DiscoveryFailure {
	out := make([]providers.DiscoveryFailure, 0, len(summaries))
	for _, summary := range summaries {
		out = append(out, providers.DiscoveryFailure{DebugTarget: summary.DebugTarget, Source: summary.Source, Code: summary.Code, Message: summary.Message})
	}
	return out
}
