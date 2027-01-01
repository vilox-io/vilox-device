package dev.vilox.mobile

import android.view.accessibility.AccessibilityEvent
import android.view.accessibility.AccessibilityWindowInfo

internal class CaptureChanged(reason: String = "NATIVE_CAPTURE_CHANGED", val rootMissing: Boolean = false) : IllegalStateException(reason)
internal class CaptureUnavailable(cause: Throwable? = null) : IllegalStateException("NATIVE_CAPTURE_UNAVAILABLE", cause)

/**
 * Count of real accessibility events observed by this executor. It is a local
 * arrival signal for readiness waits and post-input publication checks, not
 * AccessibilityEvent.getSequence() from the platform.
 */
internal class CaptureGeneration {
    data class Event(val generation: Long, val type: Int, val windowId: Int, val contentChanges: Int, val timeMs: Long)
    @Volatile private var latest = Event(0, 0, -1, 0, 0)

    fun get(): Long = latest.generation
    fun latestEvent(): Event = latest
    fun record(eventType: Int, windowId: Int, contentChanges: Int, timeMs: Long): Boolean {
        if (eventType == AccessibilityEvent.TYPE_VIEW_TEXT_SELECTION_CHANGED ||
            eventType == AccessibilityEvent.TYPE_NOTIFICATION_STATE_CHANGED ||
            eventType == AccessibilityEvent.TYPE_ANNOUNCEMENT) return false
        synchronized(this) {
            latest = Event(latest.generation + 1, eventType, windowId, contentChanges, timeMs)
        }
        return true
    }
}

internal data class CaptureWindow(
    val id: Int,
    val type: Int,
    val layer: Int,
    val parentId: Int?,
    val childIds: List<Int>,
    val bounds: List<Int>,
    val active: Boolean,
    val focused: Boolean,
    val accessibilityFocused: Boolean,
    val title: String?,
    val displayId: Int,
    val touchRegion: List<TouchRect>,
    val exactTouchRegion: Boolean,
)

// A read without an observation root carries no window inventory. It
// cannot establish that the keyboard is hidden.
internal fun List<CaptureWindow>.keyboardVisible(): Boolean? =
    if (isEmpty()) null else any { it.type == AccessibilityWindowInfo.TYPE_INPUT_METHOD }

internal data class CaptureFingerprint(
    val sessionId: String,
    val app: String,
    val activeWindowId: Int,
    val eventGeneration: Long,
    val windows: List<CaptureWindow>,
)
