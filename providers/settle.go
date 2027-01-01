package providers

import (
	"context"
	"github.com/vilox-io/vilox-device/contracts"
	"github.com/vilox-io/vilox-device/errs"
	"time"
)

func observationConflict(err error) bool {
	return errs.HasCode(err, "NATIVE_OBSERVATION_CAPTURE_CHANGED") || errs.HasCode(err, "NATIVE_OBSERVATION_BUSY")
}

// ObserveSettleWindow bounds how long a bare observe digests torn frames before
// it reads a stable one. A bare observe has no caller-supplied deadline, unlike
// wait/check. The window matches the magnitude of platform cold-start window
// churn (the splash transition that produces torn frames), not an arbitrary
// retry budget.
const ObserveSettleWindow = 3 * time.Second

// SettleObservationConflict discards a torn frame while the existing polling
// deadline remains. Other observation failures stay final.
func SettleObservationConflict(ctx context.Context, deadline time.Time, err error) error {
	if !observationConflict(err) {
		return err
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(min(100*time.Millisecond, remaining)):
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !time.Now().Before(deadline) {
			return err
		}
		return nil
	}
}

// ObserveStable is the manual observation boundary shared by Engine and MCP.
// Only the existing foreground transition conflicts may discard a frame.
// Timed assertions retain their own deadline and input is never repeated.
func ObserveStable(ctx context.Context, provider Provider, device contracts.Device, projection contracts.ObservationProjection, options CaptureOptions) (RawObservation, error) {
	deadline := time.Now().Add(ObserveSettleWindow)
	for {
		native, err := provider.Observe(ctx, device, projection, options)
		if err == nil {
			return native, nil
		}
		if err = SettleObservationConflict(ctx, deadline, err); err != nil {
			return RawObservation{}, err
		}
	}
}
