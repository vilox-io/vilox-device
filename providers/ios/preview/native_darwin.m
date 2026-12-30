#include <arpa/inet.h>
//go:build darwin && cgo

#import "native_darwin.h"

#import <AVFoundation/AVFoundation.h>
#import <CoreFoundation/CoreFoundation.h>
#import <CoreImage/CoreImage.h>
#import <CoreMedia/CoreMedia.h>
#import <CoreMediaIO/CoreMediaIO.h>
#import <CoreVideo/CoreVideo.h>
#import <Foundation/Foundation.h>
#import <QuartzCore/QuartzCore.h>
#import <VideoToolbox/VideoToolbox.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

static OSStatus viloxEnableCMIO(void) {
    static dispatch_once_t onceToken;
    static OSStatus lastStatus = 0;
    dispatch_once(&onceToken, ^{
        UInt32 allow = 1;
        CMIOObjectPropertyAddress wiredProp = {
            kCMIOHardwarePropertyAllowScreenCaptureDevices,
            kCMIOObjectPropertyScopeGlobal,
            kCMIOObjectPropertyElementMain
        };
        lastStatus = CMIOObjectSetPropertyData(
            kCMIOObjectSystemObject,
            &wiredProp,
            0,
            NULL,
            sizeof(allow),
            &allow
        );
        // On macOS 14+/iOS 17+, iOSScreenCaptureAssistant also requires the
        // wireless screen capture CMIO property to publish CoreDevice iPhones.
        CMIOObjectPropertyAddress wirelessProp = {
            kCMIOHardwarePropertyAllowWirelessScreenCaptureDevices,
            kCMIOObjectPropertyScopeGlobal,
            kCMIOObjectPropertyElementMain
        };
        CMIOObjectSetPropertyData(
            kCMIOObjectSystemObject,
            &wirelessProp,
            0,
            NULL,
            sizeof(allow),
            &allow
        );
    });
    return lastStatus;
}

static NSString *viloxNormalizeUDID(NSString *raw) {
    if (!raw) return @"";
    return [[raw stringByReplacingOccurrencesOfString:@"-" withString:@""] lowercaseString];
}

static BOOL viloxIsCanceled(int cancel_fd) {
    if (cancel_fd < 0) return NO;
    struct pollfd pfd = {.fd = cancel_fd, .events = POLLIN};
    return poll(&pfd, 1, 0) > 0;
}

static AVCaptureDevice *viloxFindIOSDevice(NSString *targetUDID, NSString *deviceName, int cancel_fd, char *diag, size_t diagLen, BOOL *canceled) {
    OSStatus cmioStatus = viloxEnableCMIO();
    NSString *normTarget = viloxNormalizeUDID(targetUDID);
    if (normTarget.length == 0) return nil;

    NSUInteger lastMuxed = 0;
    NSUInteger lastIOS = 0;
    BOOL ambiguous = NO;
    for (int attempt = 0; attempt < 24; attempt++) {
        if (viloxIsCanceled(cancel_fd)) {
            if (canceled) *canceled = YES;
            return nil;
        }
        // Pump the main RunLoop so CoreMediaIO delivers device list updates
        // while still checking cancel_fd every 150ms.
        CFRunLoopRunInMode(kCFRunLoopDefaultMode, attempt == 0 ? 0.05 : 0.15, false);
        if (viloxIsCanceled(cancel_fd)) {
            if (canceled) *canceled = YES;
            return nil;
        }
#pragma clang diagnostic push
#pragma clang diagnostic ignored "-Wdeprecated-declarations"
        NSArray<AVCaptureDevice *> *muxed = [AVCaptureDevice devicesWithMediaType:AVMediaTypeMuxed];
#pragma clang diagnostic pop
        lastMuxed = muxed.count;
        NSMutableArray<AVCaptureDevice *> *iosDevices = [NSMutableArray array];
        for (AVCaptureDevice *dev in muxed) {
            NSString *model = dev.modelID.lowercaseString ?: @"";
            NSString *name = dev.localizedName.lowercaseString ?: @"";
            NSString *mfg = dev.manufacturer.lowercaseString ?: @"";
            BOOL isIOS = [model containsString:@"ios"] || [model containsString:@"iphone"] || [model containsString:@"ipad"]
                || [name containsString:@"iphone"] || [name containsString:@"ipad"]
                || [mfg containsString:@"apple"];
            if (isIOS) {
                [iosDevices addObject:dev];
                if ([dev.uniqueID isEqualToString:targetUDID] ||
                    [viloxNormalizeUDID(dev.uniqueID) isEqualToString:normTarget]) {
                    return dev;
                }
            }
        }
        lastIOS = iosDevices.count;
        // On macOS 15+/CoreDevice, iOSScreenCaptureAssistant publishes an opaque
        // UUID as uniqueID instead of the hardware UDID, while localizedName
        // matches CoreDevice's device name. Accept it only when uniquely matched.
        if (deviceName.length > 0 && iosDevices.count > 0) {
            AVCaptureDevice *nameMatch = nil;
            int matches = 0;
            for (AVCaptureDevice *dev in iosDevices) {
                if ([dev.localizedName isEqualToString:deviceName]) {
                    nameMatch = dev;
                    matches++;
                }
            }
            if (matches == 1 && nameMatch) {
                return nameMatch;
            }
            ambiguous = matches > 1;
        }
    }
    if (diag && diagLen > 0) {
        if (ambiguous) {
            snprintf(diag, diagLen, "IOS_PREVIEW_DEVICE_AMBIGUOUS: duplicate iOS device name");
        } else {
            snprintf(diag, diagLen, "IOS_PREVIEW_DEVICE_NOT_FOUND: cmio=%d muxed=%lu ios=%lu",
                     (int)cmioStatus, (unsigned long)lastMuxed, (unsigned long)lastIOS);
        }
    }
    return nil;
}

static BOOL viloxWriteAll(int fd, const void *buf, size_t len) {
    const uint8_t *ptr = (const uint8_t *)buf;
    size_t remaining = len;
    while (remaining > 0) {
        ssize_t n = write(fd, ptr, remaining);
        if (n > 0) {
            ptr += n;
            remaining -= (size_t)n;
        } else if (n < 0 && errno == EINTR) {
            continue;
        } else {
            return NO;
        }
    }
    return YES;
}

static void viloxPutBE32(uint8_t *dst, uint32_t v) {
    dst[0] = (uint8_t)(v >> 24);
    dst[1] = (uint8_t)(v >> 16);
    dst[2] = (uint8_t)(v >> 8);
    dst[3] = (uint8_t)(v);
}

static void viloxPutBE64(uint8_t *dst, uint64_t v) {
    dst[0] = (uint8_t)(v >> 56);
    dst[1] = (uint8_t)(v >> 48);
    dst[2] = (uint8_t)(v >> 40);
    dst[3] = (uint8_t)(v >> 32);
    dst[4] = (uint8_t)(v >> 24);
    dst[5] = (uint8_t)(v >> 16);
    dst[6] = (uint8_t)(v >> 8);
    dst[7] = (uint8_t)(v);
}

static void viloxStopPerform(void *info) {
    (void)info;
    CFRunLoopStop(CFRunLoopGetMain());
}

static void viloxNoopTimer(CFRunLoopTimerRef timer, void *info) {
    (void)timer;
    (void)info;
}

@interface ViloxIOSCapture : NSObject <AVCaptureVideoDataOutputSampleBufferDelegate> {
@public
    pthread_mutex_t _lock;
    int _writeFD;
    BOOL _stopped;
    int _maxEdge;
    double _maxFPS;
    int _bitrate;
    double _minInterval;
    CFTimeInterval _lastEmit;
    CFTimeInterval _startHostTime;
    BOOL _hasStartTime;
    CFRunLoopSourceRef _stopSource;

    VTCompressionSessionRef _encoder;
    CVPixelBufferPoolRef _pixelPool;
    CIContext *_ciContext;
    AVCaptureSession *_session;
    AVCaptureVideoDataOutput *_output;
    dispatch_queue_t _queue;
    NSMutableArray<id<NSObject>> *_observers;

    int _encW;
    int _encH;
    int _inputW;
    int _inputH;
    NSData *_lastConfig;
    int32_t _nalHeaderLen;
}
- (void)handleEncodedSample:(CMSampleBufferRef)sampleBuffer;
- (void)signalStop;
- (void)stop;
@end

static void viloxVTCallback(
    void *outputCallbackRefCon,
    void *sourceFrameRefCon,
    OSStatus status,
    VTEncodeInfoFlags infoFlags,
    CMSampleBufferRef sampleBuffer
) {
    (void)sourceFrameRefCon;
    (void)infoFlags;
    if (status != noErr || !outputCallbackRefCon || !sampleBuffer || !CMSampleBufferDataIsReady(sampleBuffer)) {
        return;
    }
    @autoreleasepool {
        ViloxIOSCapture *capture = (__bridge ViloxIOSCapture *)outputCallbackRefCon;
        [capture handleEncodedSample:sampleBuffer];
    }
}

@implementation ViloxIOSCapture

- (instancetype)initWithFD:(int)fd maxEdge:(int)maxEdge maxFPS:(int)maxFPS bitrate:(int)bitrate stopSource:(CFRunLoopSourceRef)stopSource {
    self = [super init];
    if (!self) return nil;
    pthread_mutex_init(&_lock, NULL);
    _writeFD = fd;
    _stopped = NO;
    _maxEdge = maxEdge > 16 ? maxEdge : 1280;
    _maxFPS = maxFPS > 0 && maxFPS <= 60 ? (double)maxFPS : 60.0;
    _bitrate = bitrate >= 500000 ? bitrate : 4000000;
    _minInterval = _maxFPS >= 60.0 ? 0.0 : (0.85 / _maxFPS);
    _stopSource = stopSource;
    _ciContext = [CIContext contextWithOptions:@{kCIContextUseSoftwareRenderer: @NO}];
    _observers = [NSMutableArray array];
    _nalHeaderLen = 4;
    return self;
}

- (void)closeWriteFDLocked {
    if (_writeFD >= 0) {
        close(_writeFD);
        _writeFD = -1;
    }
}

- (void)signalStop {
    pthread_mutex_lock(&_lock);
    _stopped = YES;
    [self closeWriteFDLocked];
    CFRunLoopSourceRef src = _stopSource;
    pthread_mutex_unlock(&_lock);
    if (src) {
        CFRunLoopSourceSignal(src);
        CFRunLoopWakeUp(CFRunLoopGetMain());
    }
}

- (void)dealloc {
    [self teardownEncoder];
    pthread_mutex_destroy(&_lock);
}

- (void)teardownEncoder {
    if (_encoder) {
        VTCompressionSessionInvalidate(_encoder);
        CFRelease(_encoder);
        _encoder = NULL;
    }
    if (_pixelPool) {
        CVPixelBufferPoolRelease(_pixelPool);
        _pixelPool = NULL;
    }
    pthread_mutex_lock(&_lock);
    _lastConfig = nil;
    _nalHeaderLen = 4;
    pthread_mutex_unlock(&_lock);
}

- (BOOL)writePacketLockedWithFlags:(uint64_t)flags size:(uint32_t)size payload:(const void *)payload payloadLen:(size_t)payloadLen {
    if (_stopped || _writeFD < 0) return NO;
    uint8_t header[12];
    viloxPutBE64(header, flags);
    viloxPutBE32(header + 8, size);
    if (!viloxWriteAll(_writeFD, header, sizeof(header))) {
        _stopped = YES;
        return NO;
    }
    if (payload && payloadLen > 0) {
        if (!viloxWriteAll(_writeFD, payload, payloadLen)) {
            _stopped = YES;
            return NO;
        }
    }
    return YES;
}

- (BOOL)ensureEncoderWidth:(int)width height:(int)height inputWidth:(int)inputW inputHeight:(int)inputH {
    if (_encoder && width == _encW && height == _encH && inputW == _inputW && inputH == _inputH) {
        return YES;
    }
    [self teardownEncoder];

    VTCompressionSessionRef session = NULL;
    OSStatus status = VTCompressionSessionCreate(
        kCFAllocatorDefault,
        (int32_t)width,
        (int32_t)height,
        kCMVideoCodecType_H264,
        NULL,
        NULL,
        NULL,
        viloxVTCallback,
        (__bridge void *)self,
        &session
    );
    if (status != noErr || !session) {
        return NO;
    }

    VTSessionSetProperty(session, kVTCompressionPropertyKey_RealTime, kCFBooleanTrue);
    VTSessionSetProperty(session, kVTCompressionPropertyKey_AllowFrameReordering, kCFBooleanFalse);
    VTSessionSetProperty(session, kVTCompressionPropertyKey_ProfileLevel, kVTProfileLevel_H264_Main_AutoLevel);
    VTSessionSetProperty(session, kVTCompressionPropertyKey_ExpectedFrameRate, (__bridge CFTypeRef)@(_maxFPS));
    VTSessionSetProperty(session, kVTCompressionPropertyKey_MaxKeyFrameInterval, (__bridge CFTypeRef)@((int)llround(_maxFPS)));
    VTSessionSetProperty(session, kVTCompressionPropertyKey_MaxKeyFrameIntervalDuration, (__bridge CFTypeRef)@(1.0));
    VTSessionSetProperty(session, kVTCompressionPropertyKey_AverageBitRate, (__bridge CFTypeRef)@(_bitrate));
    int bytesPerSec = (_bitrate / 8) * 2;
    if (bytesPerSec < 250000) bytesPerSec = 250000;
    NSArray *rateLimits = @[@(bytesPerSec), @(1.0)];
    VTSessionSetProperty(session, kVTCompressionPropertyKey_DataRateLimits, (__bridge CFTypeRef)rateLimits);

    if (VTCompressionSessionPrepareToEncodeFrames(session) != noErr) {
        VTCompressionSessionInvalidate(session);
        CFRelease(session);
        return NO;
    }

    NSDictionary *poolAttrs = @{
        (NSString *)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA),
        (NSString *)kCVPixelBufferWidthKey: @(width),
        (NSString *)kCVPixelBufferHeightKey: @(height),
        (NSString *)kCVPixelBufferIOSurfacePropertiesKey: @{},
    };
    CVPixelBufferPoolRef pool = NULL;
    CVPixelBufferPoolCreate(kCFAllocatorDefault, NULL, (__bridge CFDictionaryRef)poolAttrs, &pool);

    _encoder = session;
    _pixelPool = pool;

    pthread_mutex_lock(&_lock);
    _encW = width;
    _encH = height;
    _inputW = inputW;
    _inputH = inputH;
    // scrcpy 5.0.1 session packet: bit 63 set, low 32 bits of flags = width, size field = height.
    uint64_t sessionFlags = (1ULL << 63) | (uint64_t)(uint32_t)width;
    // The private helper appends input geometry to each session header.
    // Keeping both sizes on stdout prevents races with a separate stderr reader.
    uint32_t geometry[] = { htonl((uint32_t)inputW), htonl((uint32_t)inputH) };
    BOOL ok = [self writePacketLockedWithFlags:sessionFlags size:(uint32_t)height
                                       payload:(const uint8_t *)geometry payloadLen:sizeof(geometry)];
    pthread_mutex_unlock(&_lock);
    if (!ok) {
        [self signalStop];
    }
    return ok;
}

- (void)handleEncodedSample:(CMSampleBufferRef)sampleBuffer {
    BOOL isKeyframe = YES;
    CFArrayRef attachments = CMSampleBufferGetSampleAttachmentsArray(sampleBuffer, false);
    if (attachments && CFArrayGetCount(attachments) > 0) {
        CFDictionaryRef first = (CFDictionaryRef)CFArrayGetValueAtIndex(attachments, 0);
        if (first) {
            CFBooleanRef notSync = (CFBooleanRef)CFDictionaryGetValue(first, kCMSampleAttachmentKey_NotSync);
            if (notSync && CFBooleanGetValue(notSync)) {
                isKeyframe = NO;
            }
        }
    }

    pthread_mutex_lock(&_lock);
    if (_stopped) {
        pthread_mutex_unlock(&_lock);
        return;
    }
    int32_t nalHeaderLen = _nalHeaderLen;
    pthread_mutex_unlock(&_lock);

    static const uint8_t startCode[4] = {0x00, 0x00, 0x00, 0x01};
    NSData *newConfig = nil;
    if (isKeyframe) {
        CMFormatDescriptionRef fmt = CMSampleBufferGetFormatDescription(sampleBuffer);
        if (fmt) {
            const uint8_t *spsPtr = NULL;
            size_t spsLen = 0;
            const uint8_t *ppsPtr = NULL;
            size_t ppsLen = 0;
            int parsedHdrLen = 4;
            OSStatus spsOk = CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                fmt, 0, &spsPtr, &spsLen, NULL, &parsedHdrLen);
            OSStatus ppsOk = CMVideoFormatDescriptionGetH264ParameterSetAtIndex(
                fmt, 1, &ppsPtr, &ppsLen, NULL, NULL);
            if (spsOk == noErr && ppsOk == noErr && spsPtr && ppsPtr && spsLen > 0 && ppsLen > 0) {
                nalHeaderLen = parsedHdrLen;
                pthread_mutex_lock(&_lock);
                _nalHeaderLen = parsedHdrLen;
                pthread_mutex_unlock(&_lock);
                NSMutableData *cfg = [NSMutableData dataWithCapacity:8 + spsLen + ppsLen];
                [cfg appendBytes:startCode length:4];
                [cfg appendBytes:spsPtr length:spsLen];
                [cfg appendBytes:startCode length:4];
                [cfg appendBytes:ppsPtr length:ppsLen];
                newConfig = cfg;
            }
        }
    }

    CMBlockBufferRef block = CMSampleBufferGetDataBuffer(sampleBuffer);
    if (!block) return;
    size_t lengthAtOffset = 0;
    size_t totalLen = 0;
    char *dataPtr = NULL;
    OSStatus status = CMBlockBufferGetDataPointer(block, 0, &lengthAtOffset, &totalLen, &dataPtr);
    int hdrSize = nalHeaderLen > 0 ? (int)nalHeaderLen : 4;
    if (status != kCMBlockBufferNoErr || totalLen <= (size_t)hdrSize) return;

    NSMutableData *contiguous = nil;
    const uint8_t *src = NULL;
    if (lengthAtOffset < totalLen || !dataPtr) {
        contiguous = [NSMutableData dataWithLength:totalLen];
        if (CMBlockBufferCopyDataBytes(block, 0, totalLen, contiguous.mutableBytes) != kCMBlockBufferNoErr) {
            return;
        }
        src = (const uint8_t *)contiguous.bytes;
    } else {
        src = (const uint8_t *)dataPtr;
    }

    NSMutableData *annexB = [NSMutableData dataWithCapacity:totalLen + 16];
    size_t offset = 0;
    while (offset + (size_t)hdrSize <= totalLen) {
        size_t nalLen = 0;
        for (int b = 0; b < hdrSize; b++) {
            nalLen = (nalLen << 8) | (size_t)src[offset + (size_t)b];
        }
        offset += (size_t)hdrSize;
        if (nalLen == 0 || offset + nalLen > totalLen) {
            break;
        }
        [annexB appendBytes:startCode length:4];
        [annexB appendBytes:(src + offset) length:nalLen];
        offset += nalLen;
    }
    if (annexB.length == 0) return;

    CMTime pts = CMSampleBufferGetPresentationTimeStamp(sampleBuffer);
    uint64_t ptsUs = 0;
    if (CMTIME_IS_NUMERIC(pts)) {
        double secs = CMTimeGetSeconds(pts);
        if (isfinite(secs) && secs >= 0.0) {
            ptsUs = (uint64_t)(secs * 1000000.0);
        }
    }
    uint64_t ptsMask = (1ULL << 61) - 1ULL;
    uint64_t frameFlags = (isKeyframe ? (1ULL << 61) : 0ULL) | (ptsUs & ptsMask);

    pthread_mutex_lock(&_lock);
    BOOL ok = YES;
    if (newConfig && (!_lastConfig || ![_lastConfig isEqualToData:newConfig])) {
        _lastConfig = newConfig;
        ok = [self writePacketLockedWithFlags:(1ULL << 62)
                                         size:(uint32_t)newConfig.length
                                      payload:newConfig.bytes
                                   payloadLen:newConfig.length];
    }
    if (ok) {
        ok = [self writePacketLockedWithFlags:frameFlags
                                         size:(uint32_t)annexB.length
                                      payload:annexB.bytes
                                   payloadLen:annexB.length];
    }
    pthread_mutex_unlock(&_lock);
    if (!ok) {
        [self signalStop];
    }
}

- (void)captureOutput:(AVCaptureOutput *)output
didOutputSampleBuffer:(CMSampleBufferRef)sampleBuffer
       fromConnection:(AVCaptureConnection *)connection {
    (void)output;
    (void)connection;
    pthread_mutex_lock(&_lock);
    BOOL stopped = _stopped;
    pthread_mutex_unlock(&_lock);
    if (stopped) return;

    CFTimeInterval now = CACurrentMediaTime();
    if (_minInterval > 0.0 && _lastEmit > 0.0 && (now - _lastEmit) < _minInterval) {
        return;
    }
    CVImageBufferRef srcBuffer = CMSampleBufferGetImageBuffer(sampleBuffer);
    if (!srcBuffer) return;

    int srcW = (int)CVPixelBufferGetWidth(srcBuffer);
    int srcH = (int)CVPixelBufferGetHeight(srcBuffer);
    if (srcW <= 0 || srcH <= 0) return;

    double longEdge = (double)(srcW > srcH ? srcW : srcH);
    double scale = (longEdge > (double)_maxEdge && _maxEdge > 0) ? ((double)_maxEdge / longEdge) : 1.0;
    int targetW = (int)llround((double)srcW * scale) & ~1;
    int targetH = (int)llround((double)srcH * scale) & ~1;
    if (targetW < 2) targetW = 2;
    if (targetH < 2) targetH = 2;

    if (![self ensureEncoderWidth:targetW height:targetH inputWidth:srcW inputHeight:srcH] || !_encoder) {
        return;
    }

    CVPixelBufferRef encodeBuffer = srcBuffer;
    CVPixelBufferRef scaledBuffer = NULL;
    if (targetW != srcW || targetH != srcH) {
        if (!_pixelPool) return;
        if (CVPixelBufferPoolCreatePixelBuffer(kCFAllocatorDefault, _pixelPool, &scaledBuffer) != kCVReturnSuccess || !scaledBuffer) {
            return;
        }
        CIImage *ci = [CIImage imageWithCVPixelBuffer:srcBuffer];
        ci = [ci imageByApplyingTransform:CGAffineTransformMakeScale(
            (CGFloat)targetW / (CGFloat)srcW,
            (CGFloat)targetH / (CGFloat)srcH
        )];
        [_ciContext render:ci toCVPixelBuffer:scaledBuffer];
        encodeBuffer = scaledBuffer;
    }

    _lastEmit = now;
    if (!_hasStartTime) {
        _startHostTime = now;
        _hasStartTime = YES;
    }
    double elapsed = now - _startHostTime;
    if (elapsed < 0.0) elapsed = 0.0;
    CMTime pts = CMTimeMake((int64_t)(elapsed * 1000000.0), 1000000);
    CMTime dur = CMTimeMake((int64_t)(1000000.0 / _maxFPS), 1000000);

    VTEncodeInfoFlags flagsOut = 0;
    OSStatus encStatus = VTCompressionSessionEncodeFrame(
        _encoder,
        encodeBuffer,
        pts,
        dur,
        NULL,
        NULL,
        &flagsOut
    );
    if (scaledBuffer) {
        CVPixelBufferRelease(scaledBuffer);
    }
    if (encStatus != noErr) {
        [self teardownEncoder];
    }
}

- (void)stop {
    pthread_mutex_lock(&_lock);
    _stopped = YES;
    _stopSource = NULL;
    [self closeWriteFDLocked];
    pthread_mutex_unlock(&_lock);

    NSNotificationCenter *center = [NSNotificationCenter defaultCenter];
    for (id<NSObject> token in _observers) {
        [center removeObserver:token];
    }
    [_observers removeAllObjects];

    [_output setSampleBufferDelegate:nil queue:nil];
    [_session stopRunning];
    if (_queue) {
        dispatch_sync(_queue, ^{});
    }
    [self teardownEncoder];
}

@end

static BOOL viloxHasCameraUsageDescription(void) {
    id desc = [[NSBundle mainBundle] objectForInfoDictionaryKey:@"NSCameraUsageDescription"];
    return [desc isKindOfClass:[NSString class]] && ((NSString *)desc).length > 0;
}

int vilox_ios_capture_auth_status(void) {
    @autoreleasepool {
        AVAuthorizationStatus status = [AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeVideo];
        if (status == AVAuthorizationStatusAuthorized) {
            return 2;
        }
        if (status == AVAuthorizationStatusNotDetermined && viloxHasCameraUsageDescription()) {
            return 1;
        }
        return 0;
    }
}

static BOOL viloxEnsureCameraAccess(int cancel_fd, BOOL *canceled) {
    AVAuthorizationStatus status = [AVCaptureDevice authorizationStatusForMediaType:AVMediaTypeVideo];
    if (status == AVAuthorizationStatusAuthorized) {
        return YES;
    }
    if (status != AVAuthorizationStatusNotDetermined || !viloxHasCameraUsageDescription()) {
        return NO;
    }
    if (viloxIsCanceled(cancel_fd)) {
        if (canceled) *canceled = YES;
        return NO;
    }
    dispatch_semaphore_t sem = dispatch_semaphore_create(0);
    __block BOOL granted = NO;
    __block BOOL wasCanceled = NO;
    dispatch_source_t cancelSrc = nil;
    dispatch_semaphore_t cancelDone = nil;
    if (cancel_fd >= 0) {
        cancelDone = dispatch_semaphore_create(0);
        cancelSrc = dispatch_source_create(DISPATCH_SOURCE_TYPE_READ, (uintptr_t)cancel_fd, 0,
                                           dispatch_get_global_queue(QOS_CLASS_UTILITY, 0));
        dispatch_source_set_event_handler(cancelSrc, ^{
            wasCanceled = YES;
            dispatch_semaphore_signal(sem);
        });
        dispatch_source_set_cancel_handler(cancelSrc, ^{
            dispatch_semaphore_signal(cancelDone);
        });
        dispatch_resume(cancelSrc);
    }
    [AVCaptureDevice requestAccessForMediaType:AVMediaTypeVideo completionHandler:^(BOOL ok) {
        granted = ok;
        dispatch_semaphore_signal(sem);
    }];
    // Pump the main RunLoop while waiting so macOS can present the TCC prompt.
    CFTimeInterval deadline = CFAbsoluteTimeGetCurrent() + 60.0;
    while (dispatch_semaphore_wait(sem, dispatch_time(DISPATCH_TIME_NOW, (int64_t)(50 * NSEC_PER_MSEC))) != 0) {
        if (CFAbsoluteTimeGetCurrent() >= deadline) {
            break;
        }
        CFRunLoopRunInMode(kCFRunLoopDefaultMode, 0.05, true);
    }
    if (cancelSrc) {
        dispatch_source_cancel(cancelSrc);
        dispatch_semaphore_wait(cancelDone, DISPATCH_TIME_FOREVER);
    }
    if (wasCanceled && canceled) {
        *canceled = YES;
    }
    return granted && !wasCanceled;
}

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
) {
    @autoreleasepool {
        if (!udid || udid[0] == '\0' || write_fd < 0) {
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_ARGUMENT_INVALID");
            return -1;
        }
#ifdef F_SETNOSIGPIPE
        fcntl(write_fd, F_SETNOSIGPIPE, 1);
#endif
        BOOL canceled = NO;
        if (!viloxEnsureCameraAccess(cancel_fd, &canceled)) {
            if (err_buf && err_buf_len > 0) {
                snprintf(err_buf, (size_t)err_buf_len, "%s",
                         canceled ? "IOS_PREVIEW_CANCELED" : "IOS_PREVIEW_CAMERA_PERMISSION_REQUIRED");
            }
            return -1;
        }
        NSString *targetUDID = [NSString stringWithUTF8String:udid];
        NSString *targetName = (device_name && device_name[0] != '\0') ? [NSString stringWithUTF8String:device_name] : @"";
        AVCaptureDevice *device = viloxFindIOSDevice(targetUDID, targetName, cancel_fd, err_buf, err_buf_len > 0 ? (size_t)err_buf_len : 0, &canceled);
        if (!device) {
            if (err_buf && err_buf_len > 0 && err_buf[0] == '\0') {
                snprintf(err_buf, (size_t)err_buf_len, "%s",
                         canceled ? "IOS_PREVIEW_CANCELED" : "IOS_PREVIEW_DEVICE_NOT_FOUND");
            }
            return -1;
        }
        if (viloxIsCanceled(cancel_fd)) {
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_CANCELED");
            return -1;
        }

        NSError *inputErr = nil;
        AVCaptureDeviceInput *input = [AVCaptureDeviceInput deviceInputWithDevice:device error:&inputErr];
        if (!input) {
            if (err_buf && err_buf_len > 0) {
                if (inputErr && [inputErr.domain isEqualToString:AVFoundationErrorDomain] &&
                    inputErr.code == AVErrorApplicationIsNotAuthorizedToUseDevice) {
                    snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_CAMERA_PERMISSION_REQUIRED");
                } else {
                    snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_INPUT_OPEN_FAILED: %s",
                             inputErr ? inputErr.localizedDescription.UTF8String : "unknown");
                }
            }
            return -1;
        }

        AVCaptureSession *session = [[AVCaptureSession alloc] init];
        [session beginConfiguration];
        if (![session canAddInput:input]) {
            [session commitConfiguration];
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_INPUT_REJECTED");
            return -1;
        }
        [session addInput:input];

        AVCaptureVideoDataOutput *output = [[AVCaptureVideoDataOutput alloc] init];
        output.alwaysDiscardsLateVideoFrames = YES;
        output.videoSettings = @{
            (NSString *)kCVPixelBufferPixelFormatTypeKey: @(kCVPixelFormatType_32BGRA)
        };
        if (![session canAddOutput:output]) {
            [session commitConfiguration];
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_OUTPUT_REJECTED");
            return -1;
        }
        [session addOutput:output];

        CFRunLoopSourceContext srcCtx = {0};
        srcCtx.perform = viloxStopPerform;
        CFRunLoopSourceRef stopSource = CFRunLoopSourceCreate(kCFAllocatorDefault, 0, &srcCtx);
        CFRunLoopAddSource(CFRunLoopGetMain(), stopSource, kCFRunLoopCommonModes);

        ViloxIOSCapture *capture = [[ViloxIOSCapture alloc] initWithFD:write_fd
                                                               maxEdge:max_edge
                                                                maxFPS:max_fps
                                                               bitrate:bitrate
                                                            stopSource:stopSource];
        if (!capture) {
            [session commitConfiguration];
            CFRunLoopSourceInvalidate(stopSource);
            CFRelease(stopSource);
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_ALLOC_FAILED");
            return -1;
        }
        dispatch_queue_t queue = dispatch_queue_create("dev.vilox.ios.preview", DISPATCH_QUEUE_SERIAL);
        capture->_session = session;
        capture->_output = output;
        capture->_queue = queue;
        [output setSampleBufferDelegate:capture queue:queue];
        [session commitConfiguration];

        // Emit scrcpy 5.0.1 69-byte handshake header so providers.NewVideoReader
        // consumes iOS and Android H.264 streams identically.
        uint8_t handshake[69];
        memset(handshake, 0, sizeof(handshake));
        const char *name = device.localizedName.UTF8String;
        if (name) {
            strncpy((char *)(handshake + 1), name, 64);
        }
        handshake[65] = 'h';
        handshake[66] = '2';
        handshake[67] = '6';
        handshake[68] = '4';
        if (!viloxWriteAll(write_fd, handshake, sizeof(handshake))) {
            CFRunLoopSourceInvalidate(stopSource);
            CFRelease(stopSource);
            if (err_buf && err_buf_len > 0) snprintf(err_buf, (size_t)err_buf_len, "IOS_PREVIEW_PIPE_WRITE_FAILED");
            return -1;
        }

        NSNotificationCenter *center = [NSNotificationCenter defaultCenter];
        __weak ViloxIOSCapture *weakCapture = capture;
        id<NSObject> errToken = [center addObserverForName:AVCaptureSessionRuntimeErrorNotification
                                                    object:session
                                                     queue:nil
                                                usingBlock:^(__unused NSNotification *note) {
            [weakCapture signalStop];
        }];
        id<NSObject> discToken = [center addObserverForName:AVCaptureDeviceWasDisconnectedNotification
                                                     object:device
                                                      queue:nil
                                                 usingBlock:^(__unused NSNotification *note) {
            [weakCapture signalStop];
        }];
        [capture->_observers addObject:errToken];
        [capture->_observers addObject:discToken];

        dispatch_source_t cancelSrc = nil;
        dispatch_semaphore_t cancelDone = nil;
        if (cancel_fd >= 0) {
            cancelDone = dispatch_semaphore_create(0);
            cancelSrc = dispatch_source_create(DISPATCH_SOURCE_TYPE_READ, (uintptr_t)cancel_fd, 0,
                                               dispatch_get_global_queue(QOS_CLASS_UTILITY, 0));
            dispatch_source_set_event_handler(cancelSrc, ^{
                [weakCapture signalStop];
            });
            dispatch_source_set_cancel_handler(cancelSrc, ^{
                dispatch_semaphore_signal(cancelDone);
            });
            dispatch_resume(cancelSrc);
        }

        CFRunLoopTimerRef keepalive = CFRunLoopTimerCreate(
            kCFAllocatorDefault,
            CFAbsoluteTimeGetCurrent() + 3600.0,
            3600.0,
            0,
            0,
            viloxNoopTimer,
            NULL
        );
        CFRunLoopAddTimer(CFRunLoopGetMain(), keepalive, kCFRunLoopCommonModes);

        [session startRunning];
        CFRunLoopRun();

        if (cancelSrc) {
            dispatch_source_cancel(cancelSrc);
            dispatch_semaphore_wait(cancelDone, DISPATCH_TIME_FOREVER);
        }
        [capture stop];
        CFRunLoopTimerInvalidate(keepalive);
        CFRelease(keepalive);
        CFRunLoopSourceInvalidate(stopSource);
        CFRelease(stopSource);
        return 0;
    }
}
