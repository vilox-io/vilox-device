#ifndef VILOX_IOS_PREVIEW_NATIVE_DARWIN_H
#define VILOX_IOS_PREVIEW_NATIVE_DARWIN_H

#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// Returns 2 if authorized for macOS camera capture, 1 if not yet determined
// (and this binary declares NSCameraUsageDescription so it can prompt), or 0
// if denied/restricted/cannot prompt.
int vilox_ios_capture_auth_status(void);

// Runs CoreMediaIO + VideoToolbox H.264 capture for the matching USB iOS
// device on the calling OS thread (must be the process main thread, driving
// CFRunLoopRun). Writes scrcpy-5.0.1-framed H.264 Annex-B packets to write_fd
// and emits "IOS_PREVIEW_SIZE <encW> <encH> <inputW> <inputH>\n" lines to
// stderr whenever dimensions change. Closing cancel_fd stops the run loop and
// tears down capture cleanly. Returns 0 on normal stop, or -1 on error (with
// err_buf populated).
int vilox_ios_capture_run(
    const char *udid,
    const char *device_name,
    int write_fd,
    int cancel_fd,
    int max_edge,
    int max_fps,
    int bitrate,
    char *err_buf,
    int err_buf_len
);

#ifdef __cplusplus
}
#endif

#endif
