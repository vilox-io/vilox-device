//go:build darwin && cgo

// Package preview owns CoreMediaIO + VideoToolbox iOS screen capture in a
// disposable helper process. It is never imported by the Engine process so
// CoreMediaIO's atexit hooks cannot deadlock Go's fork+exec subprocesses.
package preview

/*
#cgo CFLAGS: -fobjc-arc
#cgo LDFLAGS: -framework Foundation -framework CoreFoundation -framework CoreGraphics -framework AVFoundation -framework CoreMedia -framework CoreMediaIO -framework CoreImage -framework CoreVideo -framework VideoToolbox -framework QuartzCore
#include <stdlib.h>
#include "native_darwin.h"
*/
import "C"

import (
	"context"
	"errors"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

// AuthStatus reports macOS camera authorization for this helper binary:
// 2 = authorized, 1 = not determined (can prompt), 0 = denied/unavailable.
func AuthStatus() int {
	return int(C.vilox_ios_capture_auth_status())
}

// Run captures the matching USB iOS device and writes scrcpy-5.0.1-framed
// H.264 Annex-B packets to stdout. Must be called from the OS main thread.
func Run(ctx context.Context, udid, deviceName string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	writeFD, err := syscall.Dup(int(os.Stdout.Fd()))
	if err != nil {
		return err
	}
	syscall.CloseOnExec(writeFD)

	cancelR, cancelW, err := os.Pipe()
	if err != nil {
		_ = syscall.Close(writeFD)
		return err
	}
	defer cancelR.Close()
	defer cancelW.Close()
	stopCancel := context.AfterFunc(ctx, func() { _ = cancelW.Close() })
	defer stopCancel()

	cUDID := C.CString(udid)
	defer C.free(unsafe.Pointer(cUDID))
	cName := C.CString(deviceName)
	defer C.free(unsafe.Pointer(cName))

	var errBuf [256]C.char
	rc := C.vilox_ios_capture_run(
		cUDID,
		cName,
		C.int(writeFD),
		C.int(cancelR.Fd()),
		1280,
		60,
		4000000,
		&errBuf[0],
		C.int(len(errBuf)),
	)
	if rc != 0 {
		_ = syscall.Close(writeFD)
		if err := ctx.Err(); err != nil {
			return err
		}
		msg := C.GoString(&errBuf[0])
		if msg == "" {
			msg = "IOS_PREVIEW_START_FAILED"
		}
		return errors.New(msg)
	}
	return nil
}
